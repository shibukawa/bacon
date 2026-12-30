// Package api implements the Docker Engine API on top of bacon containers.
package api

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/duplex"
	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
	"github.com/shibukawa/bacon/internal/procname"
	"github.com/shibukawa/bacon/internal/shim"
)

// Daemon owns all containers.
type Daemon struct {
	Store   *image.Store
	Trace   io.Writer
	Builder *build.Engine

	volMu sync.Mutex // serializes creating, using and removing volumes; taken before mu

	mu         sync.Mutex
	containers map[string]*Ctr
	execs      map[string]*Exec
	ports      map[string]string // published host address -> container ID
	networks   map[string]*network
	ips        map[netip.Addr]*Ctr // addresses in use
	lastIP     netip.Addr
	events     *broadcaster

	// OnSpans gets the traces that programs in the containers send to the
	// default address of OpenTelemetry. nil: nothing listens there. It is set
	// before the first container starts and must not block.
	OnSpans func(*Ctr, otlp.Batch)
	// OnSightings gets requests that arrived in a container with the ID of a
	// trace, see Ctr.Watch. The same rules apply.
	OnSightings func(*Ctr, []kernel.Sighting)
	// OnBursts gets the data that went through TCP connections of a container
	// meanwhile. The same rules apply.
	OnBursts func(*Ctr, []kernel.Burst)
	// OnFile gets files that went through HTTP connections of a container, see
	// Ctr.KeepFiles. Like OnSpans it must be set early and must not block.
	OnFile func(*Ctr, httptap.File)
	// OnCheck gets the start and end of each run of a container's health check.
	// The same rules apply.
	OnCheck    func(c *Ctr, start, end time.Time)
	forwardTo  atomic.Pointer[string] // see SetForwardTo
	publishAll atomic.Bool            // see SetPublishAll

	copyUp sync.Mutex // while a new volume gets the files of an image

	lock io.Closer // on the containers on disk; nil: containers end with the daemon
	// closing is set when the daemon stops all containers to end: restart
	// policies no longer apply, and the containers do not count as stopped by
	// a user.
	closing atomic.Bool

	reaper reaperAPI // for Ryuk containers of Testcontainers

	guests *guestListener // gets the connections that containers make to the API

	// Of a daemon that stands for the dockerd of a container: that container,
	// and the connection with it.
	parent *Ctr
	nest   *nested
}

// SetForwardTo sets a URL that also gets the traces of containers that start
// from now on, see otlp.ForwardURL; "" for none.
func (d *Daemon) SetForwardTo(url string) { d.forwardTo.Store(&url) }

// ForwardTo returns the URL set with SetForwardTo.
func (d *Daemon) ForwardTo() string {
	if p := d.forwardTo.Load(); p != nil {
		return *p
	}
	return ""
}

// SetPublishAll makes the ports that containers publish without an address
// listen on all addresses of the host, as Docker does, from the next start of
// each container on. By default they listen on 127.0.0.1 only.
func (d *Daemon) SetPublishAll(on bool) { d.publishAll.Store(on) }

// PublishAll reports what SetPublishAll set.
func (d *Daemon) PublishAll() bool { return d.publishAll.Load() }

func NewDaemon(store *image.Store) (*Daemon, error) { return newDaemon(store, nil, nil) }

func newDaemon(store *image.Store, parent *Ctr, n *nested) (*Daemon, error) {
	d := &Daemon{Store: store, parent: parent, nest: n, containers: map[string]*Ctr{}, execs: map[string]*Exec{}, ports: map[string]string{}, networks: builtinNetworks(), ips: map[netip.Addr]*Ctr{}, events: newBroadcaster()}
	if err := d.openState(); err != nil {
		return nil, err
	}
	return d, d.newBuilder()
}

// Close lets another daemon use the store. Containers are not stopped.
func (d *Daemon) Close() error {
	d.closing.Store(true)
	if d.guests != nil {
		d.guests.Close()
	}
	if d.lock == nil {
		return nil
	}
	return d.lock.Close()
}

// Ctr is a container as tracked by the daemon.
type Ctr struct {
	d       *Daemon
	ID      string
	Name    string
	Created time.Time
	Config  ContainerConfig
	Host    HostConfig
	Image   *image.Image
	mounts  []mount
	nets    []endpoint  // guarded by d.mu
	up      atomic.Bool // has active endpoints; set under d.mu
	ip      netip.Addr  // from the first start until removal; guarded by d.mu
	run     *netRun     // while peers can connect; guarded by d.mu
	// allAddrs is whether the ports without an address listen on all
	// addresses, as Daemon.PublishAll was at the last start.
	allAddrs atomic.Bool

	mu           sync.Mutex
	ck           *shim.CheckpointFile // while Fork starts the copy
	shim         *shim.Shim           // from the first start by this daemon until removal
	proc         *shim.Process        // the main process, once started
	state        string               // created, running, restarting, exited, removing
	paused       bool                 // while running
	pid          int
	exitCode     int
	oomKilled    bool // memory ran out in the last run (State.OOMKilled)
	startedAt    time.Time
	finishedAt   time.Time
	errMsg       string
	exitCh       chan struct{} // closed on exit; see nextExit
	removed      chan struct{}
	restarts     int               // by the restart policy since the last start by a user
	stopped      bool              // by a user since the last start by a user; see markStoppedLocked
	restartDelay time.Duration     // see nextRestartDelayLocked
	restartTimer *time.Timer       // while restarting
	publish      map[string]string // host addresses of the published ports by portKey, while running
	health       *Health           // nil without a health check
	checks       checkLog

	nestRun   sync.Mutex // held while its own Docker daemon runs, see nested.go
	nestMu    sync.Mutex
	nest      *nested  // that daemon; guarded by nestMu
	nestPorts []string // published in the container above

	stdinW     *io.PipeWriter // while running
	out        *logBuffer
	rows, cols uint16
}

// ---- naming ----

var adjectives = []string{"admiring", "brave", "clever", "dreamy", "eager", "festive", "gifted", "happy", "jolly", "keen", "lucid", "modest", "nifty", "optimistic", "peaceful", "quirky", "relaxed", "serene", "tender", "upbeat", "vibrant", "witty", "zealous"}
var nouns = []string{"babbage", "curie", "darwin", "euler", "feynman", "gauss", "hopper", "kepler", "lovelace", "noether", "pascal", "ritchie", "shannon", "thompson", "turing", "wozniak", "yonath", "zuse"}

func randInt(n int) int {
	v, _ := rand.Int(rand.Reader, big.NewInt(int64(n)))
	return int(v.Int64())
}

func (d *Daemon) uniqueName() string {
	for {
		n := adjectives[randInt(len(adjectives))] + "_" + nouns[randInt(len(nouns))]
		if d.byNameLocked(n) == nil {
			return n
		}
	}
}

func (d *Daemon) byNameLocked(name string) *Ctr {
	name = strings.TrimPrefix(name, "/")
	for _, c := range d.containers {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// Lookup finds a container by ID, ID prefix or name.
func (d *Daemon) Lookup(ref string) (*Ctr, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lookupLocked(ref)
}

func (d *Daemon) lookupLocked(ref string) (*Ctr, error) {
	if c, ok := d.containers[ref]; ok {
		return c, nil
	}
	if c := d.byNameLocked(ref); c != nil {
		return c, nil
	}
	var found *Ctr
	for id, c := range d.containers {
		if strings.HasPrefix(id, ref) {
			if found != nil {
				return nil, fmt.Errorf("multiple IDs found with provided prefix: %s", ref)
			}
			found = c
		}
	}
	if found == nil {
		return nil, notFound("No such container: " + ref)
	}
	return found, nil
}

func (d *Daemon) list() []*Ctr {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*Ctr, 0, len(d.containers))
	for _, c := range d.containers {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

type apiError struct {
	code int
	msg  string
}

func (e *apiError) Error() string { return e.msg }

// StatusCode returns the HTTP status for the error.
func (e *apiError) StatusCode() int { return e.code }

func notFound(msg string) error   { return &apiError{404, msg} }
func conflict(msg string) error   { return &apiError{409, msg} }
func badRequest(msg string) error { return &apiError{400, msg} }

// ---- lifecycle ----

// Create registers a new container.
func (d *Daemon) Create(name string, cfg ContainerConfig, host HostConfig, netCfg NetworkingConfig) (*Ctr, error) {
	im, err := d.Store.Lookup(cfg.Image)
	if err != nil {
		return nil, notFound("No such image: " + cfg.Image)
	}
	if _, err := kernel.ContainerCaps(host.Privileged, host.CapAdd, host.CapDrop); err != nil {
		return nil, badRequest(err.Error())
	}
	if err := host.check(); err != nil {
		return nil, err
	}
	if _, ok := host.sharesNetwork(); ok && cfg.Hostname != "" {
		return nil, badRequest("conflicting options: hostname and the network mode")
	}
	if err := d.checkNestedDevices(host); err != nil {
		return nil, err
	}
	if err := validateHealthcheck(cfg.Healthcheck); err != nil {
		return nil, badRequest(err.Error())
	}
	if err := validateRestartPolicy(host); err != nil {
		return nil, err
	}
	cfg.Healthcheck = mergeHealthcheck(cfg.Healthcheck, im.Config.Config.Healthcheck)
	ryuk, err := d.asRyuk(&cfg, &host)
	if err != nil {
		return nil, err
	}
	created := false
	defer func() {
		if !created {
			d.reaper.bind(ryuk, "") // forget the secret
		}
	}()
	d.volMu.Lock()
	defer d.volMu.Unlock()
	var declared map[string]struct{} // get anonymous volumes
	if !memFS(cfg, host) {
		declared = merged(im.Config.Config.Volumes, cfg.Volumes)
	}
	mounts, err := d.resolveMountsLocked(host, declared)
	defer func() {
		for _, m := range mounts {
			if !created && m.fresh {
				os.RemoveAll(d.volumeDir(m.Volume))
			}
		}
	}()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	if err := d.checkLinksLocked(host); err != nil {
		d.mu.Unlock()
		return nil, err
	}
	if name != "" {
		if d.byNameLocked(name) != nil {
			d.mu.Unlock()
			return nil, conflict(fmt.Sprintf("Conflict. The container name \"/%s\" is already in use.", strings.TrimPrefix(name, "/")))
		}
	} else {
		name = d.uniqueName()
	}
	c := d.newCtr(name, cfg, host, im)
	if ref, ok := host.sharesNetwork(); ok { // by ID, as it may be renamed
		if o, err := d.lookupLocked(ref); err == nil {
			c.Host.NetworkMode = "container:" + o.ID
		}
	}
	c.mounts, c.nets = mounts, d.endpointsLocked(host, netCfg)
	if cfg.Hostname != "" { // a name of the container like the aliases
		for i := range c.nets {
			c.nets[i].Aliases = append(c.nets[i].Aliases, cfg.Hostname)
		}
	}
	d.containers[c.ID] = c
	d.mu.Unlock()
	d.reaper.bind(ryuk, c.ID)
	created = true
	c.mu.Lock()
	err = c.saveLocked()
	c.mu.Unlock()
	if err != nil {
		d.Remove(c, true)
		return nil, err
	}
	c.event("create", nil)
	return c, nil
}

// memFS reports whether the writable layer of the container is kept in
// memory and discarded on stop: a tmpfs on / (docker run --tmpfs / or
// --mount type=tmpfs,target=/) or the "bacon.memfs" label (-l bacon.memfs).
// The label's presence enables it unless set to an explicit false value.
// The directories declared as volumes without a name (VOLUME of the image,
// docker run -v /path) then stay in the writable layer too.
func memFS(cfg ContainerConfig, host HostConfig) bool {
	if v, ok := cfg.Labels["bacon.memfs"]; ok && v != "0" && v != "false" {
		return true
	}
	if _, ok := host.Tmpfs["/"]; ok {
		return true
	}
	return slices.ContainsFunc(host.Mounts, func(m Mount) bool {
		return m.Type == "tmpfs" && path.Clean(m.Target) == "/"
	})
}

func (d *Daemon) newCtr(name string, cfg ContainerConfig, host HostConfig, im *image.Image) *Ctr {
	return &Ctr{
		rows: uint16(host.ConsoleSize[0]), cols: uint16(host.ConsoleSize[1]),
		d: d, ID: container.NewID(), Name: strings.TrimPrefix(name, "/"), Created: time.Now(),
		Config: cfg, Host: host, Image: im, state: "created",
		exitCh: make(chan struct{}), removed: make(chan struct{}), out: newLogBuffer(),
	}
}

// DefaultMemory is what a container without a limit gets: half of the
// host's memory, at most 8 GiB, as WSL 2 gives its VM; 2 GiB if the host's
// is unknown. It is a multiple of 2 MiB, as the hypervisors want of guest
// memory (KVM refuses a slot that is not one of pages). Memory is taken from the host only as the container uses it,
// so this is a ceiling, not what each container costs.
func DefaultMemory() uint64 { return defaultMemory(hostos.TotalMemory()) }

func defaultMemory(host uint64) uint64 {
	if host == 0 {
		return 2 << 30
	}
	return max(min(host/2, 8<<30), 256<<20) &^ (2<<20 - 1)
}

// gpuWarning says why an Android container will draw its screen on the
// CPU, as its spec will have it (AndroidGPU); "" if it will not.
func (c *Ctr) gpuWarning() string {
	im := c.Image.Config.Config
	spec := container.Spec{Android: container.IsAndroid(im.Labels, im.Env)}
	spec.AndroidDevices(c.Config.Labels)
	for _, r := range c.Host.DeviceRequests {
		spec.GPU = spec.GPU || r.wantsGPU()
	}
	if err := spec.AndroidGPU(c.Config.Labels["bacon.gpu"]); err != nil {
		return err.Error()
	}
	return ""
}

func (c *Ctr) spec() (container.Spec, error) {
	cfg, host := c.Config, c.Host
	spec := container.Spec{
		Image: c.Image, Name: c.Name, ImageName: cfg.Image, Cmd: cfg.Cmd, Env: cfg.Env, WorkingDir: cfg.WorkingDir,
		User: cfg.User, Hostname: cfg.Hostname, TTY: cfg.Tty, ExtraHosts: host.ExtraHosts,
		RAM: DefaultMemory(), Trace: c.d.Trace, Publish: map[uint16]string{}, PublishUDP: map[uint16]string{},
		Rows: c.rows, Cols: c.cols,
	}
	caps, err := kernel.ContainerCaps(host.Privileged, host.CapAdd, host.CapDrop)
	if err != nil {
		return spec, badRequest(err.Error())
	}
	spec.Caps, spec.Privileged = &caps, host.Privileged
	for _, o := range host.SecurityOpt {
		switch o {
		case "no-new-privileges", "no-new-privileges:true", "no-new-privileges=true":
			spec.NoNewPrivs = true
		}
	}
	if err := c.applyResources(&spec); err != nil {
		return spec, err
	}
	spec.NoNetwork = host.isolated()
	if host.NetworkMode == "host" { // every port is published
		spec.HostNetwork = "127.0.0.1"
		if c.d.PublishAll() {
			spec.HostNetwork = "0.0.0.0"
		}
	}
	if host.Memory > 0 {
		spec.RAM = uint64(host.Memory)
		if spec.RAM < 256<<20 {
			spec.RAM = 256 << 20
		}
	}
	spec.MemFS = memFS(cfg, host)
	// The SDKs of OpenTelemetry send to the monitor unless the image or the
	// user names another receiver, or the label "bacon.otel" is 0 or false.
	if v := cfg.Labels["bacon.otel"]; v != "0" && v != "false" && (c.d.OnSpans != nil || c.d.ForwardTo() != "") &&
		!setsOTLPEndpoint(cfg.Env) && !setsOTLPEndpoint(c.Image.Config.Config.Env) {
		spec.DefaultEnv = otelEnv(c.Service())
	}
	if cfg.Entrypoint != nil {
		spec.EntrypointSet = true
		spec.Entrypoint = cfg.Entrypoint
	}
	spec.DockerSockets = c.dockerSockets()
	for _, m := range c.mounts {
		if m.Socket {
			continue
		}
		m.OwnerOnly = m.Volume != ""
		// Docker fills a new volume when the container is created.
		m.Populate = m.Volume != "" && !m.NoCopy && c.startedAt.IsZero()
		spec.Binds = append(spec.Binds, m.Bind)
	}
	for _, r := range host.DeviceRequests {
		if r.wantsGPU() {
			spec.AddGPU()
			break
		}
	}
	// The label "bacon.strace" (bacon run --strace) traces the system calls
	// of the container to its standard error.
	if v, ok := cfg.Labels["bacon.strace"]; ok && v != "0" && v != "false" {
		spec.Trace, spec.TraceOutput = io.Discard, true // the shim writes to the container's output
	}
	for _, dev := range host.Devices {
		if err := spec.AddDevice(dev.PathOnHost + ":" + dev.PathInContainer); err != nil {
			return spec, badRequest(err.Error())
		}
	}
	if container.IsAndroid(c.Image.Config.Config.Labels, c.Image.Config.Config.Env) {
		if err := spec.AndroidImage(); err != nil {
			return spec, badRequest(err.Error())
		}
	}
	spec.AndroidDevices(cfg.Labels)
	if err := spec.SetScreen(cfg.Labels[container.LabelScreen]); err != nil {
		return spec, badRequest(err.Error())
	}
	spec.AndroidGPU(cfg.Labels["bacon.gpu"]) // the warning was at create (gpuWarning)
	for port, binds := range c.portBindings() {
		p, proto, _ := strings.Cut(port, "/")
		publish := spec.Publish
		switch proto {
		case "", "tcp":
		case "udp":
			publish = spec.PublishUDP
		default: // sctp
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			continue
		}
		for _, b := range binds {
			ip := b.HostIP
			if ip == "" || ip == "0.0.0.0" || ip == "::" {
				ip = "127.0.0.1"
				if c.allAddrs.Load() {
					ip = "0.0.0.0"
				}
			}
			hp := b.HostPort
			if hp == "" {
				hp = "0" // a free one, as in Docker (claimPorts)
			}
			if c.d.parent != nil {
				ip = nestedAddr(b.HostIP)
			}
			publish[uint16(n)] = net.JoinHostPort(ip, hp)
		}
	}
	return spec, nil
}

// otelEnv makes the SDKs of OpenTelemetry send traces to the monitor, also if
// they would send nothing or to another address by default.
func otelEnv(service string) []string {
	return []string{
		"OTEL_SERVICE_NAME=" + service,
		"OTEL_TRACES_EXPORTER=otlp",
		"OTEL_METRICS_EXPORTER=none", // the monitor does not use them
		"OTEL_LOGS_EXPORTER=none",
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:" + strconv.Itoa(otlp.HTTPPort),
		"OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
		"OTEL_BSP_SCHEDULE_DELAY=1000", // ms; 5 s by default
	}
}

// setsOTLPEndpoint tells whether env names a receiver of OTLP, such as
// OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT. Then the
// rest of the settings of OpenTelemetry are left alone too: the exporters of
// metrics and logs stay on for that receiver.
func setsOTLPEndpoint(env []string) bool {
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "OTEL_EXPORTER_OTLP_") && strings.HasSuffix(k, "ENDPOINT") {
			return true
		}
	}
	return false
}

func parseBind(s string) (container.Bind, error) {
	var b container.Bind
	rest := s
	opts := ""
	// The guest path starts at the last ":/" ; options follow it.
	i := strings.LastIndex(rest, ":/")
	if i <= 0 {
		return b, fmt.Errorf("invalid bind %q", s)
	}
	b.Host, rest = rest[:i], rest[i+1:]
	if j := strings.Index(rest, ":"); j >= 0 {
		rest, opts = rest[:j], rest[j+1:]
	}
	b.Guest = rest
	for _, o := range strings.Split(opts, ",") {
		if o == "ro" {
			b.ReadOnly = true
		}
	}
	return b, nil
}

// hasBindOption reports whether an entry of Binds ends with the option.
func hasBindOption(s, option string) bool {
	_, opts, _ := strings.Cut(s[max(strings.LastIndex(s, ":/"), 0)+1:], ":")
	return slices.Contains(strings.Split(opts, ","), option)
}

// Start boots the container.
func (c *Ctr) Start() error {
	c.mu.Lock()
	if c.paused {
		c.mu.Unlock()
		return conflict("cannot start a paused container, try unpause instead")
	}
	if c.state == "running" {
		c.mu.Unlock()
		return nil
	}
	if c.state == "removing" {
		c.mu.Unlock()
		return conflict("container is being removed")
	}
	if c.d.parent != nil && c.d.closing.Load() {
		c.mu.Unlock()
		return conflict(errNestedEnds.Error())
	}
	// Started by a user: the restart policy starts over, as in Docker.
	c.cancelRestartLocked()
	if c.state == "restarting" {
		c.state = "exited"
	}
	c.stopped, c.restarts, c.restartDelay = false, 0, 0
	err := c.startLocked(false)
	if err == nil {
		c.mu.Unlock()
		c.event("start", nil)
		return nil
	}
	err = c.startFailedLocked(err)
	c.mu.Unlock()
	if c.Host.AutoRemove { // "docker run --rm" waits for this
		c.d.RemoveWithVolumes(c, true)
	}
	return err
}

// startFailedLocked records that the container could not start and returns
// the error as Docker words it. The caller holds c.mu.
func (c *Ctr) startFailedLocked(err error) error {
	err, c.exitCode = startError(err)
	c.errMsg = err.Error()
	if c.state == "restarting" {
		c.state = "exited"
	}
	c.updateLocked()
	c.d.releasePorts(c)
	c.out.endRun()
	close(c.nextExitLocked()) // clients attach and wait before they start it
	return err
}

// startError words errors like Docker, whose CLI derives the exit code of
// docker run from the text.
func startError(err error) (error, int) {
	var ae *apiError
	if errors.As(err, &ae) {
		return err, 128
	}
	msg := err.Error()
	switch {
	case strings.HasSuffix(msg, ": ENOENT"):
		return &apiError{400, strings.TrimSuffix(msg, "ENOENT") + "executable file not found"}, 127
	case strings.HasSuffix(msg, ": EACCES"):
		return &apiError{400, strings.TrimSuffix(msg, "EACCES") + "permission denied"}, 126
	}
	return &apiError{400, msg}, 128
}

// android reports whether the container runs Android (it has binder).
func (c *Ctr) android() bool {
	for _, dev := range c.Host.Devices {
		switch path.Clean(dev.PathOnHost) {
		case "/dev/binder", "/dev/hwbinder", "/dev/vndbinder":
			return true
		}
	}
	return false
}

// processName returns the name under which Windows shows the container.
func (c *Ctr) processName() string {
	name := procname.ForImage(c.Config.Image, c.Image.Names)
	// VS Code, Zed and the dev container CLI find their containers by this label.
	if _, ok := c.Config.Labels["devcontainer.local_folder"]; ok {
		name = procname.DevContainer(name)
	}
	return name
}

// launchLocked starts the process that holds the container's files and runs it,
// and reports whether there was none. run says that the container is about to
// run, which may need a new process. The caller holds c.mu.
func (c *Ctr) launchLocked(run bool) (fresh bool, err error) {
	if c.shim != nil && !c.shim.Dead() {
		// One that does not outlive the daemon keeps its files in its
		// process, so that goes on.
		if !run || !c.kept() || !c.shim.Spent() {
			return false, nil
		}
		c.shim.Leave() // it saves the files
	}
	label := shim.Label{
		Exe:  c.processName(),
		Args: []string{"--name", c.Name, "--image", c.Config.Image, "--id", c.ID[:12]},
	}
	if c.android() {
		// Its cameras and microphone keep macOS's permission across builds.
		label.Version = Version
	}
	c.shim, err = shim.Launch(c.d.Store.Root, c.ID, c.kept(), label)
	if err != nil {
		c.shim = nil
	}
	return true, err
}

// startLocked runs the container. With restore it continues from the
// checkpoint that was written for it.
func (c *Ctr) startLocked(restore bool) error {
	c.allAddrs.Store(c.d.PublishAll())
	if err := c.checkNestedMounts(); err != nil {
		return err
	}
	spec, err := c.spec()
	if err != nil {
		return err
	}
	var stdinR *io.PipeReader
	var stdinW *io.PipeWriter
	if c.Config.OpenStdin && !restore {
		stdinR, stdinW = io.Pipe()
		spec.Stdin = stdinR
	}
	spec.Stdout, spec.Stderr = streamWriter{c.out, 1}, streamWriter{c.out, 2}
	if c.Config.Tty {
		spec.Stderr = spec.Stdout
	}
	if err := c.d.claimPorts(c, spec.Publish, spec.PublishUDP); err != nil {
		return err
	}
	c.publish = map[string]string{}
	for p, a := range spec.Publish {
		c.publish[portKey(int(p), "tcp")] = a
	}
	for p, a := range spec.PublishUDP {
		c.publish[portKey(int(p), "udp")] = a
	}
	if err := c.shareNetwork(&spec); err != nil {
		return err
	}
	if c.d.parent != nil { // also the ports of the container that shares its network
		c.d.hidePorts(spec.Publish, spec.PublishUDP)
	}
	if err := c.d.attachNetworks(c); err != nil {
		return err
	}
	defer func() {
		if c.state != "running" {
			c.up.Store(false)
			c.closeNestedLocked()
		}
	}()
	if err := c.listenNestedLocked(); err != nil {
		return err
	}
	token := container.NewID() // as long as a token has to be
	spec.Network = c.networkSpec(token)
	spec.DirectDNS = c.dnsDirect()
	fresh, err := c.launchLocked(true)
	if err != nil {
		return err
	}
	if f := c.d.OnSpans; f != nil {
		c.shim.OnSpans(func(b otlp.Batch) { f(c, b) })
	}
	c.shim.ForwardTo(c.d.ForwardTo())
	if f := c.d.OnSightings; f != nil {
		c.shim.OnSightings(func(l []kernel.Sighting) { f(c, l) })
	}
	if f := c.d.OnBursts; f != nil {
		c.shim.OnBursts(func(l []kernel.Burst) { f(c, l) })
	}
	if f := c.d.OnFile; f != nil {
		c.shim.OnFile(func(x httptap.File) { f(c, x) })
	}
	c.shim.OnDial(func(what string, conn *duplex.Conn) { c.d.dialed(c, what, conn) })
	c.out.begin()
	for _, b := range spec.Binds {
		if !restore && b.NeedsCopyUp() {
			// Only one container at a time fills a volume.
			c.d.copyUp.Lock()
			defer c.d.copyUp.Unlock()
			break
		}
	}
	proc, err := c.shim.StartWith(spec, restore, c.ck)
	if err != nil {
		if fresh {
			if c.kept() {
				c.shim.Leave() // with the files of earlier runs
			} else {
				c.shim.Close()
			}
			c.shim = nil
		}
		return err
	}
	c.state = "running"
	c.proc = proc
	c.pid = c.shim.PID()
	c.startedAt = time.Now()
	c.exitCode, c.oomKilled = 0, false
	c.errMsg = ""
	c.stdinW = stdinW
	exitCh := c.nextExitLocked()
	c.startHealthLocked()
	c.updateLocked()
	c.joinPeers(proc.PeerAddr, token)
	go func() {
		<-proc.Ended()
		c.leavePeers()
		c.out.release() // a stalled client must not keep the container running
		<-proc.Done()
		code, err := proc.Result()
		c.mu.Lock()
		c.paused = false
		if c.state != "removing" {
			c.state = "exited"
		}
		c.exitCode, c.oomKilled = code, proc.OOMKilled()
		if err != nil {
			c.errMsg = err.Error()
		}
		c.finishedAt = time.Now()
		if c.health != nil {
			c.health.Status = healthUnhealthy // like docker
		}
		restart := c.scheduleRestartLocked(code)
		c.updateLocked()
		if stdinR != nil {
			stdinW.Close()
			stdinR.Close()
			c.stdinW = nil
		}
		c.closeNestedLocked()
		c.d.releasePorts(c)
		c.up.Store(false)
		c.out.endRun()
		close(exitCh) // before anyone can start it again
		c.mu.Unlock()
		if c.oomKilled {
			c.event("oom", nil) // before die, as in Docker
		}
		c.event("die", map[string]string{"exitCode": strconv.Itoa(code)})
		if c.Host.AutoRemove && !restart {
			c.d.RemoveWithVolumes(c, true)
		}
	}()
	return nil
}

// nextExitLocked returns the channel that is closed when the current run
// ends, or the next one if the container is not running. The caller holds
// c.mu.
func (c *Ctr) nextExitLocked() chan struct{} {
	select {
	case <-c.exitCh:
		c.exitCh = make(chan struct{})
	default:
	}
	return c.exitCh
}

// claimPorts reserves the published ports. A container opens them only when
// its program listens, which is too late to report a conflict. UDP ports are
// kept apart from TCP ports with the same number by a suffix. A binding to
// port 0, or to none, gets a free port now, in tcp or udp, as in Docker: clients such as
// Testcontainers ask for it as soon as the container has started.
func (d *Daemon) claimPorts(c *Ctr, tcp, udp map[uint16]string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, addr := range tcp {
		if _, used := d.ports[addr]; used {
			return &apiError{500, fmt.Sprintf("Bind for %s failed: port is already allocated", addr)}
		}
	}
	for _, addr := range udp {
		if _, used := d.ports[addr+"/udp"]; used {
			return &apiError{500, fmt.Sprintf("Bind for %s failed: port is already allocated", addr+"/udp")}
		}
	}
	for _, m := range []struct {
		publish map[uint16]string
		proto   string
	}{{tcp, "tcp"}, {udp, "udp"}} {
		for port, addr := range m.publish {
			if host, ok := strings.CutSuffix(addr, ":"+emulatorHostPort); ok {
				free, err := d.freeEmulatorPortLocked(host)
				if err != nil {
					return &apiError{500, fmt.Sprintf("Bind for adbd failed: %v (the label %s=off publishes none)", err, LabelADB)}
				}
				addr = free
				m.publish[port] = addr
			} else if host, ok := strings.CutSuffix(addr, ":0"); ok {
				free, err := d.freePortLocked(host, m.proto)
				if err != nil {
					return &apiError{500, fmt.Sprintf("Bind for %s failed: %v", addr, err)}
				}
				addr = free
				m.publish[port] = addr
			}
			if m.proto == "udp" {
				d.ports[addr+"/udp"] = c.ID
			} else {
				d.ports[addr] = c.ID
			}
		}
	}
	return nil
}

// freePortLocked returns an address on host with a port of proto (tcp or
// udp) that nothing uses and no container has claimed. The caller holds d.mu.
func (d *Daemon) freePortLocked(host, proto string) (string, error) {
	shown := host
	if d.parent != nil {
		host = "127.0.0.1" // the address is one of the container above
	}
	for range 100 {
		var addr, key string
		hp := net.JoinHostPort(strings.Trim(host, "[]"), "0")
		if proto == "udp" {
			pc, err := net.ListenPacket("udp", hp)
			if err != nil {
				return "", err
			}
			addr = pc.LocalAddr().String()
			pc.Close()
			key = addr + "/udp"
		} else {
			ln, err := net.Listen("tcp", hp)
			if err != nil {
				return "", err
			}
			addr = ln.Addr().String()
			ln.Close()
			key = addr
		}
		if host != shown {
			_, port, _ := net.SplitHostPort(addr)
			addr = shown + ":" + port
			key = addr + strings.TrimPrefix(key, net.JoinHostPort(host, port))
		}
		if _, used := d.ports[key]; !used {
			return addr, nil
		}
	}
	return "", errors.New("no free port")
}

func (d *Daemon) releasePorts(c *Ctr) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for addr, id := range d.ports {
		if id == c.ID {
			delete(d.ports, addr)
		}
	}
}

// killTimeout is how long a killed container may take to end.
const killTimeout = 30 * time.Second

// Stop sends the stop signal, then kills after timeout.
func (c *Ctr) Stop(timeout time.Duration, sig int) {
	c.mu.Lock()
	if c.state == "restarting" {
		c.cancelRestartLocked()
		c.state = "exited"
		c.markStoppedLocked()
		c.updateLocked()
		c.mu.Unlock()
		return
	}
	if c.state != "running" {
		c.mu.Unlock()
		return
	}
	c.markStoppedLocked()
	sh := c.shim
	exitCh := c.exitCh
	c.mu.Unlock()
	if sig == 0 {
		sig = kernel.SignalNumber(c.effective().StopSignal)
		if sig == 0 {
			sig = 15
		}
	}
	sh.Signal(sig)
	c.mu.Lock()
	if c.exitCh == exitCh {
		c.unpauseLocked() // to handle the signal
	}
	c.mu.Unlock()
	select {
	case <-exitCh:
		return
	case <-time.After(timeout):
	}
	c.mu.Lock()
	if c.exitCh == exitCh {
		c.out.release()
	}
	c.mu.Unlock()
	sh.Kill()
	select {
	case <-exitCh:
	case <-time.After(killTimeout):
		sh.Terminate()
		<-exitCh
	}
}

func (c *Ctr) Kill(sig int) error {
	c.mu.Lock()
	if c.state == "restarting" {
		c.cancelRestartLocked()
		c.state = "exited"
		c.markStoppedLocked()
		c.updateLocked()
		c.mu.Unlock()
		return nil
	}
	if c.state != "running" {
		c.mu.Unlock()
		return conflict(fmt.Sprintf("Container %s is not running", c.ID[:12]))
	}
	sh := c.shim
	if sig == 9 {
		c.out.release()
		c.paused = false // the kernel ends the pause
	}
	// As in Docker, the signals that end it keep the restart policy from
	// starting it again; others leave that to how the program ends.
	stop := kernel.SignalNumber(cmp.Or(c.Config.StopSignal, c.Image.Config.Config.StopSignal))
	if sig == 9 || sig == cmp.Or(stop, 15) {
		c.markStoppedLocked()
	}
	c.mu.Unlock()
	if sig == 9 {
		sh.Kill()
	} else {
		sh.Signal(sig)
	}
	if sig != 9 && sig == cmp.Or(stop, 15) {
		// The signal that ends it: a paused container goes on to handle
		// it, as docker stop does.
		c.mu.Lock()
		if c.shim == sh {
			c.unpauseLocked()
		}
		c.mu.Unlock()
	}
	return nil
}

// Remove deletes a container.
func (d *Daemon) Remove(c *Ctr, force bool) error {
	c.mu.Lock()
	if (c.state == "running" || c.state == "restarting") && !force {
		c.mu.Unlock()
		return conflict(fmt.Sprintf("You cannot remove a %s container %s. Stop the container before attempting removal or force remove", c.state, c.ID[:12]))
	}
	c.cancelRestartLocked()
	running := c.state == "running"
	c.mu.Unlock()
	if running {
		c.Stop(0, 9)
	}
	c.mu.Lock()
	if c.state == "removing" {
		// Also by the end of a container with AutoRemove.
		c.mu.Unlock()
		<-c.removed
		return nil
	}
	c.state = "removing"
	sh := c.shim
	c.mu.Unlock()
	if c.kept() {
		// First, so that it cannot come back with a part of its files.
		os.Remove(d.ctrFile(c.ID))
	}
	if sh != nil {
		sh.Close()
	} else if c.kept() {
		if err := shim.Remove(d.Store.Root, c.ID); err != nil {
			fmt.Fprintf(os.Stderr, "bacon: files of a removed container are left: %v\n", err)
		}
	}
	c.removeNested()
	d.reaper.forget(c.ID)
	d.mu.Lock()
	delete(d.containers, c.ID)
	d.releaseIPsLocked(c)
	for id, e := range d.execs {
		if e.Ctr == c {
			delete(d.execs, id)
		}
	}
	d.mu.Unlock()
	c.out.endRun()
	close(c.removed)
	c.event("destroy", nil)
	return nil
}

func (c *Ctr) Resize(h, w uint16) {
	c.mu.Lock()
	c.rows, c.cols = h, w
	proc, running := c.proc, c.state == "running"
	c.mu.Unlock()
	if running {
		proc.Resize(h, w)
	}
}

// statusString renders docker ps STATUS.
func (c *Ctr) statusString() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case "running":
		s := "Up " + humanDuration(time.Since(c.startedAt))
		if c.paused {
			return s + " (Paused)"
		}
		switch st := c.healthStatusLocked(); st {
		case healthNone:
		case healthStarting:
			s += " (health: starting)"
		default:
			s += " (" + st + ")"
		}
		return s
	case "exited":
		return fmt.Sprintf("Exited (%d) %s ago", c.exitCode, humanDuration(time.Since(c.finishedAt)))
	case "restarting":
		return fmt.Sprintf("Restarting (%d) %s ago", c.exitCode, humanDuration(time.Since(c.finishedAt)))
	case "created":
		return "Created"
	}
	return c.state
}

func humanDuration(d time.Duration) string {
	switch s := int(d.Seconds()); {
	case s < 1:
		return "Less than a second"
	case s == 1:
		return "1 second"
	case s < 60:
		return fmt.Sprintf("%d seconds", s)
	case s < 120:
		return "About a minute"
	case s < 3600:
		return fmt.Sprintf("%d minutes", s/60)
	case s < 7200:
		return "About an hour"
	case s < 48*3600:
		return fmt.Sprintf("%d hours", s/3600)
	default:
		return fmt.Sprintf("%d days", s/86400)
	}
}

// ---- exec ----

type Exec struct {
	ID       string
	Ctr      *Ctr
	Config   ExecConfig
	mu       sync.Mutex
	running  bool
	exitCode int
	done     chan struct{}
	pid      int
	proc     *shim.Process
	started  bool
}

func (d *Daemon) NewExec(c *Ctr, cfg ExecConfig) (*Exec, error) {
	c.mu.Lock()
	running, paused := c.state == "running", c.paused
	c.mu.Unlock()
	if !running {
		return nil, conflict(fmt.Sprintf("container %s is not running", c.ID))
	}
	if paused {
		return nil, c.errPaused("exec")
	}
	e := &Exec{ID: container.NewID(), Ctr: c, Config: cfg, done: make(chan struct{})}
	d.mu.Lock()
	d.execs[e.ID] = e
	d.mu.Unlock()
	return e, nil
}

func (d *Daemon) LookupExec(id string) (*Exec, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.execs[id]; ok {
		return e, nil
	}
	return nil, notFound("No such exec instance: " + id)
}

// Start runs the exec'd process with the given streams.
func (e *Exec) Start(stdin io.Reader, stdout, stderr io.Writer, rows, cols uint16) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return conflict("exec already started")
	}
	e.started = true
	e.mu.Unlock()
	c := e.Ctr
	c.mu.Lock()
	sh, running, paused := c.shim, c.state == "running", c.paused
	c.mu.Unlock()
	if paused {
		close(e.done)
		return c.errPaused("exec")
	}
	if !running {
		close(e.done)
		return conflict("container is not running")
	}
	if !e.Config.AttachStdin {
		stdin = nil
	}
	p, err := sh.Exec(container.ExecSpec{
		Argv: e.Config.Cmd, Env: e.Config.Env, WorkingDir: e.Config.WorkingDir, User: e.Config.User,
		Privileged: e.Config.Privileged, TTY: e.Config.Tty, Stdin: stdin, Stdout: stdout, Stderr: stderr, Rows: rows, Cols: cols,
	})
	if err != nil {
		e.mu.Lock()
		e.exitCode = 126
		if strings.Contains(err.Error(), "ENOENT") {
			e.exitCode = 127
		}
		e.mu.Unlock()
		close(e.done)
		return err
	}
	e.mu.Lock()
	e.running = true
	e.pid = p.PID
	e.proc = p
	e.mu.Unlock()
	go func() {
		<-p.Done()
		code, _ := p.Result()
		e.mu.Lock()
		e.running = false
		e.exitCode = code
		e.mu.Unlock()
		close(e.done)
	}()
	return nil
}
