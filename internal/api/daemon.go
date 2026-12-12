//go:build windows

// Package api implements the Docker Engine API on top of tct containers.
package api

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/tct/internal/build"
	"github.com/shibukawa/tct/internal/container"
	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/kernel"
	"github.com/shibukawa/tct/internal/shim"
)

// Daemon owns all containers.
type Daemon struct {
	Store   *image.Store
	Trace   io.Writer
	Builder *build.Engine

	mu         sync.Mutex
	containers map[string]*Ctr
	execs      map[string]*Exec
	events     *broadcaster
}

func NewDaemon(store *image.Store) (*Daemon, error) {
	d := &Daemon{Store: store, containers: map[string]*Ctr{}, execs: map[string]*Exec{}, events: newBroadcaster()}
	return d, d.newBuilder()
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

	mu         sync.Mutex
	rt         *shim.Container // the running container's shim process
	state      string          // created, running, exited, removing
	pid        int
	exitCode   int
	startedAt  time.Time
	finishedAt time.Time
	errMsg     string
	exitCh     chan struct{} // closed on each exit, replaced on start
	removed    chan struct{}
	restarts   int

	stdinW     *io.PipeWriter
	stdinR     *io.PipeReader
	out        *logBuffer
	rows, cols uint16
}

// ---- output plumbing ----

type logEntry struct {
	stream int // 1 stdout, 2 stderr
	data   []byte
	t      time.Time
}

// logBuffer records container output and fans it out to followers.
type logBuffer struct {
	mu      sync.Mutex
	entries []logEntry
	size    int
	subs    map[chan logEntry]struct{}
	closed  bool
}

func newLogBuffer() *logBuffer { return &logBuffer{subs: map[chan logEntry]struct{}{}} }

func (l *logBuffer) write(stream int, p []byte) {
	e := logEntry{stream: stream, data: append([]byte(nil), p...), t: time.Now()}
	l.mu.Lock()
	l.entries = append(l.entries, e)
	l.size += len(p)
	for l.size > 32<<20 && len(l.entries) > 1 {
		l.size -= len(l.entries[0].data)
		l.entries = l.entries[1:]
	}
	for ch := range l.subs {
		select {
		case ch <- e:
		default: // slow follower: drop
		}
	}
	l.mu.Unlock()
}

// follow returns past entries and a channel for new ones.
func (l *logBuffer) follow() ([]logEntry, chan logEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	past := append([]logEntry(nil), l.entries...)
	ch := make(chan logEntry, 4096)
	l.subs[ch] = struct{}{}
	return past, ch
}

func (l *logBuffer) unfollow(ch chan logEntry) {
	l.mu.Lock()
	delete(l.subs, ch)
	l.mu.Unlock()
}

type streamWriter struct {
	l      *logBuffer
	stream int
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.l.write(w.stream, p)
	return len(p), nil
}

// ---- events ----

type broadcaster struct {
	mu   sync.Mutex
	subs map[chan map[string]any]struct{}
}

func newBroadcaster() *broadcaster { return &broadcaster{subs: map[chan map[string]any]struct{}{}} }

func (b *broadcaster) emit(ev map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (d *Daemon) event(typ, action, id string, attrs map[string]string) {
	now := time.Now()
	d.events.emit(map[string]any{
		"Type": typ, "Action": action, "status": action, "id": id,
		"Actor": map[string]any{"ID": id, "Attributes": attrs},
		"scope": "local", "time": now.Unix(), "timeNano": now.UnixNano(),
	})
}

// ---- naming ----

var adjectives = []string{"admiring", "brave", "clever", "dreamy", "eager", "festive", "gifted", "happy", "jolly", "keen", "lucid", "modest", "nifty", "optimistic", "peaceful", "quirky", "relaxed", "serene", "tender", "upbeat", "vibrant", "witty", "zealous"}
var nouns = []string{"babbage", "curie", "darwin", "euler", "feynman", "gauss", "hopper", "kepler", "lovelace", "noether", "pascal", "ritchie", "shannon", "thompson", "turing", "wozniak", "yonath", "zuse"}

func randInt(n int) int {
	v, _ := rand.Int(rand.Reader, big.NewInt(int64(n)))
	return int(v.Int64())
}

func newID() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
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

func notFound(msg string) error   { return &apiError{404, msg} }
func conflict(msg string) error   { return &apiError{409, msg} }
func badRequest(msg string) error { return &apiError{400, msg} }

// ---- lifecycle ----

// Create registers a new container.
func (d *Daemon) Create(name string, cfg ContainerConfig, host HostConfig) (*Ctr, error) {
	im, err := d.Store.Lookup(cfg.Image)
	if err != nil {
		return nil, notFound("No such image: " + cfg.Image)
	}
	d.mu.Lock()
	if name != "" {
		if d.byNameLocked(name) != nil {
			d.mu.Unlock()
			return nil, conflict(fmt.Sprintf("Conflict. The container name \"/%s\" is already in use.", strings.TrimPrefix(name, "/")))
		}
	} else {
		name = d.uniqueName()
	}
	c := &Ctr{
		d: d, ID: newID(), Name: strings.TrimPrefix(name, "/"), Created: time.Now(),
		Config: cfg, Host: host, Image: im, state: "created",
		exitCh: make(chan struct{}), removed: make(chan struct{}), out: newLogBuffer(),
	}
	d.containers[c.ID] = c
	d.mu.Unlock()
	d.event("container", "create", c.ID, map[string]string{"name": c.Name, "image": cfg.Image})
	return c, nil
}

func (c *Ctr) spec() (container.Spec, error) {
	cfg, host := c.Config, c.Host
	spec := container.Spec{
		Image: c.Image, Cmd: cfg.Cmd, Env: cfg.Env, WorkingDir: cfg.WorkingDir,
		User: cfg.User, Hostname: cfg.Hostname, TTY: cfg.Tty, ExtraHosts: host.ExtraHosts,
		RAM: 2 << 30, Trace: c.d.Trace, Publish: map[uint16]string{},
		Rows: c.rows, Cols: c.cols,
	}
	if host.Memory > 0 {
		spec.RAM = uint64(host.Memory)
		if spec.RAM < 256<<20 {
			spec.RAM = 256 << 20
		}
	}
	// A tmpfs on / (docker run --tmpfs / or --mount type=tmpfs,target=/)
	// or the "tct.memfs" label (-l tct.memfs) keeps the writable layer in
	// memory and discards it on stop. The label's presence enables it
	// unless set to an explicit false value.
	if v, ok := cfg.Labels["tct.memfs"]; ok && v != "0" && v != "false" {
		spec.MemFS = true
	}
	if _, ok := host.Tmpfs["/"]; ok {
		spec.MemFS = true
	}
	for _, m := range host.Mounts {
		if m.Type == "tmpfs" && path.Clean(m.Target) == "/" {
			spec.MemFS = true
		}
	}
	if cfg.Entrypoint != nil {
		spec.EntrypointSet = true
		spec.Entrypoint = cfg.Entrypoint
	}
	for _, b := range host.Binds {
		bind, err := parseBind(b)
		if err != nil {
			return spec, badRequest(err.Error())
		}
		spec.Binds = append(spec.Binds, bind)
	}
	for _, m := range host.Mounts {
		switch m.Type {
		case "bind", "":
			spec.Binds = append(spec.Binds, container.Bind{Host: m.Source, Guest: m.Target, ReadOnly: m.ReadOnly})
		case "volume":
			src, err := c.d.volumePath(m.Source)
			if err != nil {
				return spec, err
			}
			spec.Binds = append(spec.Binds, container.Bind{Host: src, Guest: m.Target, ReadOnly: m.ReadOnly})
		case "tmpfs":
			// The container's upper layer already behaves like tmpfs here.
		}
	}
	for _, dev := range host.Devices {
		if err := spec.AddDevice(dev.PathOnHost + ":" + dev.PathInContainer); err != nil {
			return spec, badRequest(err.Error())
		}
	}
	for port, binds := range host.PortBindings {
		p, proto, _ := strings.Cut(port, "/")
		if proto != "" && proto != "tcp" {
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
			}
			hp := b.HostPort
			if hp == "" {
				hp = p
			}
			spec.Publish[uint16(n)] = ip + ":" + hp
		}
	}
	return spec, nil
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

// Start boots the container.
func (c *Ctr) Start() error {
	c.mu.Lock()
	if c.state == "running" {
		c.mu.Unlock()
		return nil
	}
	if c.state == "removing" {
		c.mu.Unlock()
		return conflict("container is being removed")
	}
	spec, err := c.spec()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	exitCh, err := c.launch(spec, false)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	c.d.event("container", "start", c.ID, map[string]string{"name": c.Name})
	go c.monitor(exitCh)
	return nil
}

// launch runs the container in a new shim process, from scratch or (restore)
// from the checkpoint written for it. Called with c.mu held.
func (c *Ctr) launch(spec container.Spec, restore bool) (chan struct{}, error) {
	var stdin io.Reader
	if c.Config.OpenStdin && !restore {
		c.stdinR, c.stdinW = io.Pipe()
		stdin = c.stdinR
	}
	var stdout, stderr io.Writer = streamWriter{c.out, 1}, streamWriter{c.out, 2}
	if c.Config.Tty {
		stderr = stdout
	}
	// Each container runs in its own process (see package shim).
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	rt, err := shim.Start(exe, shim.StartArgs{
		StoreRoot: c.d.Store.Root, ID: c.ID, Spec: spec, Trace: c.d.Trace != nil,
		OpenStdin: stdin != nil, Restore: restore,
	}, stdin, stdout, stderr)
	if err != nil {
		c.errMsg = err.Error()
		return nil, &apiError{400, err.Error()}
	}
	c.rt = rt
	c.state = "running"
	c.pid = rt.PID
	c.startedAt = time.Now()
	c.exitCode = 0
	c.errMsg = ""
	exitCh := make(chan struct{})
	c.exitCh = exitCh
	return exitCh, nil
}

// monitor waits for the container's shim to finish and records the exit.
func (c *Ctr) monitor(exitCh chan struct{}) {
	c.mu.Lock()
	rt := c.rt
	c.mu.Unlock()
	code := rt.Wait()
	rt.Close()
	c.mu.Lock()
	c.state = "exited"
	c.exitCode = code
	c.finishedAt = time.Now()
	if c.stdinW != nil {
		c.stdinW.Close()
		c.stdinR.Close()
	}
	c.mu.Unlock()
	close(exitCh)
	c.d.event("container", "die", c.ID, map[string]string{"name": c.Name, "exitCode": strconv.Itoa(code)})
	if c.Host.AutoRemove {
		c.d.Remove(c, true)
	}
}

// Stop sends the stop signal, then kills after timeout.
func (c *Ctr) Stop(timeout time.Duration, sig int) {
	c.mu.Lock()
	if c.state != "running" {
		c.mu.Unlock()
		return
	}
	rt := c.rt
	exitCh := c.exitCh
	c.mu.Unlock()
	if sig == 0 {
		sig = kernel.SignalNumber(c.Config.StopSignal)
		if sig == 0 {
			sig = 15
		}
	}
	rt.Signal(1, sig)
	select {
	case <-exitCh:
	case <-time.After(timeout):
		rt.Kill()
		<-exitCh
	}
}

func (c *Ctr) Kill(sig int) error {
	c.mu.Lock()
	if c.state != "running" {
		c.mu.Unlock()
		return conflict(fmt.Sprintf("Container %s is not running", c.ID[:12]))
	}
	rt := c.rt
	c.mu.Unlock()
	if sig == 9 {
		rt.Kill()
	} else {
		rt.Signal(1, sig)
	}
	return nil
}

// Remove deletes a container.
func (d *Daemon) Remove(c *Ctr, force bool) error {
	c.mu.Lock()
	if c.state == "running" && !force {
		c.mu.Unlock()
		return conflict(fmt.Sprintf("You cannot remove a running container %s. Stop the container before attempting removal or force remove", c.ID[:12]))
	}
	if c.state == "removing" {
		c.mu.Unlock()
		return nil
	}
	running := c.state == "running"
	c.mu.Unlock()
	if running {
		c.Stop(0, 9)
	}
	c.mu.Lock()
	if c.state == "removing" {
		// Removed meanwhile by AutoRemove (docker rm -f of a --rm container).
		c.mu.Unlock()
		return nil
	}
	c.state = "removing"
	rt := c.rt
	c.mu.Unlock()
	if rt != nil {
		rt.Close()
	}
	os.RemoveAll(filepath.Join(d.Store.Root, "containers", c.ID))
	d.mu.Lock()
	delete(d.containers, c.ID)
	d.mu.Unlock()
	close(c.removed)
	d.event("container", "destroy", c.ID, map[string]string{"name": c.Name})
	return nil
}

func (c *Ctr) Resize(h, w uint16) {
	c.mu.Lock()
	c.rows, c.cols = h, w
	rt := c.rt
	running := c.state == "running" && c.Config.Tty
	c.mu.Unlock()
	if running {
		rt.Resize(0, h, w)
	}
}

// statusString renders docker ps STATUS.
func (c *Ctr) statusString() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case "running":
		return "Up " + humanDuration(time.Since(c.startedAt))
	case "exited":
		return fmt.Sprintf("Exited (%d) %s ago", c.exitCode, humanDuration(time.Since(c.finishedAt)))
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
	proc     *shim.Exec
	started  bool
}

func (d *Daemon) NewExec(c *Ctr, cfg ExecConfig) (*Exec, error) {
	c.mu.Lock()
	running := c.state == "running"
	c.mu.Unlock()
	if !running {
		return nil, conflict(fmt.Sprintf("container %s is not running", c.ID))
	}
	e := &Exec{ID: newID(), Ctr: c, Config: cfg, done: make(chan struct{})}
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
	rt := c.rt
	running := c.state == "running"
	c.mu.Unlock()
	if !running {
		return conflict("container is not running")
	}
	if !e.Config.AttachStdin {
		stdin = nil
	}
	p, err := rt.Exec(container.ExecSpec{
		Argv: e.Config.Cmd, Env: e.Config.Env, WorkingDir: e.Config.WorkingDir, User: e.Config.User,
		TTY: e.Config.Tty, Rows: rows, Cols: cols,
	}, stdin, stdout, stderr)
	if err != nil {
		close(e.done)
		e.exitCode = 126
		if strings.Contains(err.Error(), "ENOENT") {
			e.exitCode = 127
		}
		return err
	}
	e.mu.Lock()
	e.running = true
	e.pid = p.PID
	e.proc = p
	e.mu.Unlock()
	go func() {
		code := p.Wait()
		e.mu.Lock()
		e.running = false
		e.exitCode = code
		e.mu.Unlock()
		close(e.done)
	}()
	return nil
}

// ForkRequest is the body of POST /containers/{id}/fork.
type ForkRequest struct {
	Labels     map[string]string `json:"Labels"`
	HostConfig struct {
		PortBindings map[string][]PortBinding `json:"PortBindings"`
		AutoRemove   bool                     `json:"AutoRemove"`
	} `json:"HostConfig"`
}

// Fork copies the running container src into a new running container (a tct
// extension: POST /containers/{id}/fork). The copy continues from src's
// current state (processes, memory, open files, writable layer) and gets its
// own port bindings; everything else is taken over from src. src's shim
// writes a checkpoint, and a new shim runs the copy from it: WHP maps guest
// memory for only one partition per process.
func (d *Daemon) Fork(src *Ctr, name string, req ForkRequest) (*Ctr, error) {
	cfg := src.Config
	cfg.Labels = map[string]string{}
	for k, v := range src.Config.Labels {
		cfg.Labels[k] = v
	}
	for k, v := range req.Labels {
		cfg.Labels[k] = v
	}
	host := src.Host
	host.PortBindings = req.HostConfig.PortBindings
	host.AutoRemove = req.HostConfig.AutoRemove
	d.mu.Lock()
	if name != "" && d.byNameLocked(name) != nil {
		d.mu.Unlock()
		return nil, conflict(fmt.Sprintf("Conflict. The container name \"/%s\" is already in use.", strings.TrimPrefix(name, "/")))
	} else if name == "" {
		name = d.uniqueName()
	}
	d.mu.Unlock()
	c := &Ctr{
		d: d, ID: newID(), Name: strings.TrimPrefix(name, "/"), Created: time.Now(),
		Config: cfg, Host: host, Image: src.Image, state: "created",
		exitCh: make(chan struct{}), removed: make(chan struct{}), out: newLogBuffer(),
	}
	src.mu.Lock()
	rt := src.rt
	running := src.state == "running" && rt != nil
	c.rows, c.cols = src.rows, src.cols
	src.mu.Unlock()
	if !running {
		return nil, conflict(fmt.Sprintf("Container %s is not running", src.ID[:12]))
	}
	spec, err := c.spec()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(d.Store.Root, "containers", c.ID)
	if err := rt.Checkpoint(c.ID); err != nil {
		os.RemoveAll(dir)
		return nil, &apiError{500, "fork: " + err.Error()}
	}
	c.mu.Lock()
	exitCh, err := c.launch(spec, true)
	c.mu.Unlock()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	d.mu.Lock()
	if d.byNameLocked(c.Name) != nil { // taken meanwhile
		d.mu.Unlock()
		c.mu.Lock()
		c.rt.Kill()
		c.rt.Close()
		c.mu.Unlock()
		os.RemoveAll(dir)
		return nil, conflict(fmt.Sprintf("Conflict. The container name \"/%s\" is already in use.", c.Name))
	}
	d.containers[c.ID] = c
	d.mu.Unlock()
	d.event("container", "create", c.ID, map[string]string{"name": c.Name, "image": cfg.Image, "forkedFrom": src.ID})
	d.event("container", "start", c.ID, map[string]string{"name": c.Name})
	go c.monitor(exitCh)
	return c, nil
}

// publishedAddrs returns the host addresses a running container listens on
// for its published ports, by container port.
func (c *Ctr) publishedAddrs() map[uint16]string {
	c.mu.Lock()
	rt := c.rt
	running := c.state == "running"
	c.mu.Unlock()
	if !running || rt == nil {
		return nil
	}
	m, _ := rt.Ports()
	return m
}

// hostPort resolves a port binding to the host address in use: the one
// listened on if the container listens on the port (a binding to port 0
// gets one from the system), else the configured one.
func hostPort(addrs map[uint16]string, port int, b PortBinding) (string, int) {
	ip, hp := b.HostIP, b.HostPort
	if a, ok := addrs[uint16(port)]; ok {
		if h, p, err := net.SplitHostPort(a); err == nil {
			ip, hp = h, p
		}
	}
	if ip == "" || ip == "0.0.0.0" || ip == "::" {
		ip = "127.0.0.1"
	}
	n, _ := strconv.Atoi(hp)
	if hp == "" {
		n = port
	}
	return ip, n
}
