package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/procname"
)

func openStore() *image.Store {
	s, err := image.Open(image.DefaultRoot())
	if err == nil {
		err = setRegistries(s.Root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		os.Exit(1)
	}
	return s
}

// runOptions are the flags of bacon run that bacon itself understands.
type runOptions struct {
	detach, interactive, tty, rm, init, privileged bool
	memfs, strace, inProcess                       bool
	name, workdir, user, hostname, entrypoint      string
	network, restart, memory, gpus, platform, pull string
	stopSignal                                     string
	stopTimeout                                    int
	env, envFile, publish, volume, addHost         []string
	device, label, tmpfs, capAdd, capDrop, secOpt  []string

	cpus, cpuset, shmSize                          string
	cpuPeriod, cpuQuota, pidsLimit                 int64
	readOnly, publishAll                           bool
	ulimit, sysctl, dns, dnsSearch, dnsOpt, expose []string
	groupAdd, volumesFrom                          []string
}

func runFlags(o *runOptions) *pflag.FlagSet {
	fs := newFlags("run")
	fs.BoolVarP(&o.detach, "detach", "d", false, "run in the background and print the container ID")
	fs.BoolVarP(&o.interactive, "interactive", "i", false, "keep stdin open")
	fs.BoolVarP(&o.tty, "tty", "t", false, "allocate a pseudo-TTY")
	fs.BoolVar(&o.rm, "rm", false, "remove the container when it exits")
	fs.StringVar(&o.name, "name", "", "name of the container")
	fs.StringArrayVarP(&o.env, "env", "e", nil, "set an environment variable (KEY=VALUE, or KEY from here)")
	fs.StringArrayVar(&o.envFile, "env-file", nil, "read environment variables from a file")
	fs.StringArrayVarP(&o.publish, "publish", "p", nil, "publish a port: [IP:]HOSTPORT:CONTAINERPORT[/tcp|/udp] (127.0.0.1 if no IP)")
	fs.StringArrayVarP(&o.volume, "volume", "v", nil, "bind mount HOSTPATH:/path[:ro], use volume NAME:/path[:ro][:nocopy], or /path for a new volume")
	fs.StringArrayVar(&o.volumesFrom, "volumes-from", nil, "mount the volumes of a container: CONTAINER[:ro]")
	fs.BoolVarP(&o.publishAll, "publish-all", "P", false, "publish all exposed ports on free ports")
	fs.StringArrayVar(&o.expose, "expose", nil, "expose a port: PORT[/tcp|/udp]")
	fs.StringVarP(&o.workdir, "workdir", "w", "", "working directory")
	fs.StringVarP(&o.user, "user", "u", "", "user[:group]")
	fs.StringVarP(&o.hostname, "hostname", "h", "", "hostname")
	fs.StringVar(&o.entrypoint, "entrypoint", "\x00", "override the entrypoint")
	fs.StringVarP(&o.memory, "memory", "m", "", "memory of the container, like 512m or 4g")
	fs.StringVar(&o.cpus, "cpus", "", "number of CPUs, like 1.5")
	fs.Int64Var(&o.cpuPeriod, "cpu-period", 0, "period of --cpu-quota in microseconds")
	fs.Int64Var(&o.cpuQuota, "cpu-quota", 0, "microseconds of CPU time per period")
	fs.StringVar(&o.cpuset, "cpuset-cpus", "", "CPUs to use, like 0-2 or 0,1 (only their number counts)")
	fs.Int64Var(&o.pidsLimit, "pids-limit", 0, "limit the number of processes and threads (-1 for unlimited)")
	fs.StringArrayVar(&o.ulimit, "ulimit", nil, "limit of the processes: NAME=SOFT[:HARD], like nofile=1024:2048")
	fs.BoolVar(&o.readOnly, "read-only", false, "make the root filesystem read-only")
	fs.StringVar(&o.shmSize, "shm-size", "", "size of /dev/shm (default 64m)")
	fs.StringArrayVar(&o.sysctl, "sysctl", nil, "set a kernel parameter of the container, like net.core.somaxconn=1024")
	fs.StringVar(&o.network, "network", "", "connect to a network, or none")
	fs.StringArrayVarP(&o.label, "label", "l", nil, "set a label KEY=VALUE")
	fs.StringVar(&o.restart, "restart", "", "restart policy: no, always, unless-stopped, on-failure[:N]")
	fs.StringArrayVar(&o.addHost, "add-host", nil, "add HOST:IP to /etc/hosts")
	fs.StringArrayVar(&o.dns, "dns", nil, "address of a DNS server")
	fs.StringArrayVar(&o.dnsSearch, "dns-search", nil, "domain to search for names")
	fs.StringArrayVar(&o.dnsOpt, "dns-option", nil, "option for /etc/resolv.conf")
	fs.StringArrayVar(&o.groupAdd, "group-add", nil, "another group of the user")
	fs.StringArrayVar(&o.device, "device", nil, "add a device: /dev/snd (sound and microphone), /dev/snd/pcmC0D0p (sound only), /dev/video10 (hardware video decoder and encoder)")
	fs.StringVar(&o.gpus, "gpus", "", "expose the host GPUs: all (experimental)")
	fs.StringArrayVar(&o.tmpfs, "tmpfs", nil, "mount a tmpfs (/ keeps the writable layer in memory)")
	fs.BoolVar(&o.init, "init", false, "run an init process as PID 1")
	fs.BoolVar(&o.privileged, "privileged", false, "give all capabilities")
	fs.StringArrayVar(&o.capAdd, "cap-add", nil, "add a capability")
	fs.StringArrayVar(&o.capDrop, "cap-drop", nil, "drop a capability")
	fs.StringArrayVar(&o.secOpt, "security-opt", nil, "security option (no-new-privileges)")
	fs.StringVar(&o.stopSignal, "stop-signal", "", "signal that stops the container")
	fs.IntVar(&o.stopTimeout, "stop-timeout", -1, "seconds to wait before killing the container on stop")
	fs.StringVar(&o.platform, "platform", "", "platform of the image (only the one of this machine)")
	fs.StringVar(&o.pull, "pull", "missing", "pull the image: missing, always, never")
	fs.BoolVar(&o.memfs, "memfs", false, "keep the writable layer in memory; discard all changes on exit")
	fs.BoolVar(&o.strace, "strace", false, "trace system calls to standard error")
	fs.BoolVar(&o.inProcess, "in-process", false, "run the container in this process, without bacon serve (for debugging)")
	fs.MarkHidden("in-process")
	return fs
}

const runSynopsis = "[OPTIONS] IMAGE [COMMAND] [ARG...]"

func cmdRun(args []string) int {
	var o runOptions
	fs := runFlags(&o)
	parseFlags(fs, "run", args, runSynopsis)
	if fs.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "%s run requires at least 1 argument.\nSee '%s run --help'.\n", prog(), prog())
		return 125
	}
	ref, cmd := canonicalAndroid(fs.Arg(0)), fs.Args()[1:]
	if o.inProcess {
		return runInProcess(&o, ref, cmd)
	}
	if o.tty && o.interactive && !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintln(os.Stderr, "the input device is not a TTY")
		return 1
	}
	req, err := o.createRequest(ref, cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\nSee '%s run --help'.\n", prog(), err, prog())
		return 125
	}
	e := mustEngine()
	q := url.Values{}
	if o.name != "" {
		q.Set("name", o.name)
	}
	if o.platform != "" {
		q.Set("platform", o.platform)
	}
	if o.pull == "always" {
		if err := e.pull(ref, o.platform); err != nil {
			return failRun(err)
		}
	}
	var created struct {
		Id       string
		Warnings []string
	}
	err = e.do("POST", "/containers/create?"+q.Encode(), req, &created)
	if he := (*httpError)(nil); errors.As(err, &he) && he.code == 404 && o.pull == "missing" {
		fmt.Fprintf(os.Stderr, "Unable to find image '%s' locally\n", ref)
		if isPulledAndroid(ref) {
			// No registry has it (Docker Hub answers 401): bacon android
			// pull makes it here.
			if code := ensureAndroidImage(e, ref, false); code != 0 {
				return code
			}
		} else if isAndroidName(ref) {
			fmt.Fprintf(os.Stderr, "%s: %s is not an image of a registry: bacon android pull makes android:17 (and android:17-play, 16, 14) on this computer\n"+
				"(bacon android run makes it if it is not here, and starts and shows it)\n", prog(), ref)
			return 125
		} else if err := e.pull(ref, o.platform); err != nil {
			return failRun(err)
		}
		err = e.do("POST", "/containers/create?"+q.Encode(), req, &created)
	}
	if err != nil {
		return failRun(err)
	}
	for _, w := range created.Warnings {
		fmt.Fprintln(os.Stderr, "WARNING:", w)
	}
	return e.runContainer(created.Id, &o)
}

// runContainer starts a created container, and unless detached, connects
// the terminal to it until it ends.
func (e *engine) runContainer(id string, o *runOptions) int {
	ctr := "/containers/" + id
	if o.detach {
		if err := e.do("POST", ctr+"/start", nil, nil); err != nil {
			e.do("DELETE", ctr+"?force=1", nil, nil)
			return failRun(err)
		}
		fmt.Println(id)
		return 0
	}
	conn, br, err := e.hijack("POST", ctr+"/attach?stream=1&stdout=1&stderr=1&stdin="+bool01(o.interactive), nil)
	if err != nil {
		e.do("DELETE", ctr+"?force=1", nil, nil)
		return failRun(err)
	}
	defer conn.Close()
	cond := "next-exit"
	if o.rm {
		cond = "removed"
	}
	waitRes, err := e.request("POST", ctr+"/wait?condition="+cond, nil)
	if err != nil {
		e.do("DELETE", ctr+"?force=1", nil, nil)
		return failRun(err)
	}
	defer waitRes.Body.Close()
	restore := func() {}
	if o.tty && o.interactive {
		restore = rawTerminal()
	}
	if err := e.do("POST", ctr+"/start", nil, nil); err != nil {
		restore()
		e.do("DELETE", ctr+"?force=1", nil, nil)
		return failRun(err)
	}
	done := make(chan struct{})
	defer close(done)
	if o.tty {
		go e.followSize(ctr+"/resize", done)
	} else {
		// Without a TTY, Ctrl+C is a signal for the container.
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(sigs)
		go func() {
			for s := range sigs {
				name := "SIGINT"
				if s == syscall.SIGTERM {
					name = "SIGTERM"
				}
				e.do("POST", ctr+"/kill?signal="+name, nil, nil)
			}
		}()
	}
	if o.interactive {
		go copyInput(conn)
	}
	output := make(chan struct{})
	go func() {
		copyOutput(br, o.tty)
		close(output)
	}()
	var w struct {
		StatusCode int
		Error      *struct{ Message string }
	}
	err = json.NewDecoder(waitRes.Body).Decode(&w)
	select { // the rest of the output is on its way
	case <-output:
	case <-time.After(2 * time.Second):
	}
	restore()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: lost bacon serve: %v\n", prog(), err)
		return 125
	}
	if w.Error != nil && w.Error.Message != "" {
		fmt.Fprintln(os.Stderr, "Error response from daemon:", w.Error.Message)
	}
	return w.StatusCode
}

func bool01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// failRun prints an error of docker run and returns its exit code, which
// docker derives from the text as well.
func failRun(err error) int {
	fail(err)
	msg := err.Error()
	switch {
	case strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file or directory"):
		return 127
	case strings.Contains(msg, "permission denied"):
		return 126
	}
	return 125
}

// createRequest turns the flags into the request of docker create.
func (o *runOptions) createRequest(ref string, cmd []string) (*api.CreateRequest, error) {
	r := &api.CreateRequest{}
	c, h := &r.ContainerConfig, &r.HostConfig
	c.Image, c.Cmd = ref, cmd
	c.Tty, c.OpenStdin, c.StdinOnce = o.tty, o.interactive, o.interactive
	c.AttachStdin, c.AttachStdout, c.AttachStderr = o.interactive, !o.detach, !o.detach
	c.WorkingDir, c.User, c.Hostname = o.workdir, o.user, o.hostname
	c.StopSignal = o.stopSignal
	if o.stopTimeout >= 0 {
		c.StopTimeout = &o.stopTimeout
	}
	if o.entrypoint != "\x00" {
		c.Entrypoint = []string{}
		if o.entrypoint != "" {
			c.Entrypoint = []string{o.entrypoint}
		}
	}
	for _, f := range o.envFile {
		vars, err := readEnvFile(f)
		if err != nil {
			return nil, err
		}
		c.Env = append(c.Env, vars...)
	}
	c.Env = append(c.Env, resolveEnv(o.env)...)
	c.Labels = map[string]string{}
	for _, l := range o.label {
		k, v, _ := strings.Cut(l, "=")
		c.Labels[k] = v
	}
	if o.memfs {
		c.Labels["bacon.memfs"] = "true"
	}
	if o.strace {
		c.Labels["bacon.strace"] = "true"
	}
	h.AutoRemove, h.NetworkMode, h.ExtraHosts = o.rm, o.network, o.addHost
	h.Privileged, h.CapAdd, h.CapDrop, h.SecurityOpt = o.privileged, o.capAdd, o.capDrop, o.secOpt
	if o.init {
		h.Init = &o.init
	}
	if r, c, ok := terminalSize(); ok && o.tty {
		h.ConsoleSize = [2]uint{r, c}
	}
	if o.memory != "" {
		n, err := parseBytes(o.memory)
		if err != nil {
			return nil, fmt.Errorf("invalid --memory %q: %w", o.memory, err)
		}
		h.Memory = n
	}
	if err := o.resources(h); err != nil {
		return nil, err
	}
	if o.restart != "" {
		name, n, _ := strings.Cut(o.restart, ":")
		h.RestartPolicy.Name = name
		if n != "" {
			h.RestartPolicy.MaximumRetryCount, _ = strconv.Atoi(n)
		}
	}
	switch o.gpus {
	case "":
	case "all":
		h.DeviceRequests = []api.DeviceRequest{{Count: -1, Capabilities: [][]string{{"gpu"}}}}
	default:
		return nil, errors.New(`--gpus supports only "all"`)
	}
	for _, d := range o.device {
		host, guest, _ := strings.Cut(d, ":")
		guest, _, _ = strings.Cut(guest, ":")
		h.Devices = append(h.Devices, api.Device{PathOnHost: host, PathInContainer: guest})
	}
	for _, t := range o.tmpfs {
		if h.Tmpfs == nil {
			h.Tmpfs = map[string]string{}
		}
		p, opts, _ := strings.Cut(t, ":")
		h.Tmpfs[p] = opts
	}
	h.PortBindings = map[string][]api.PortBinding{}
	for _, p := range o.publish {
		ip, hp, cp, err := parsePublish(p)
		if err != nil {
			return nil, err
		}
		if c.ExposedPorts == nil {
			c.ExposedPorts = map[string]struct{}{}
		}
		c.ExposedPorts[cp] = struct{}{}
		h.PortBindings[cp] = append(h.PortBindings[cp], api.PortBinding{HostIP: ip, HostPort: hp})
	}
	for _, p := range o.expose {
		_, _, port, err := parsePublish(p)
		if err != nil {
			return nil, fmt.Errorf("invalid --expose %q", p)
		}
		if c.ExposedPorts == nil {
			c.ExposedPorts = map[string]struct{}{}
		}
		c.ExposedPorts[port] = struct{}{}
	}
	for _, v := range o.volume {
		if strings.HasPrefix(v, "/") && !strings.Contains(v, ":") {
			// -v /path: an anonymous volume, as docker sends it.
			if c.Volumes == nil {
				c.Volumes = map[string]struct{}{}
			}
			c.Volumes[v] = struct{}{}
			continue
		}
		b, err := bindFlag(v)
		if err != nil {
			return nil, err
		}
		h.Binds = append(h.Binds, b)
	}
	return r, nil
}

// resources turns the flags about resources and surroundings into settings.
func (o *runOptions) resources(h *api.HostConfig) error {
	if o.cpus != "" {
		n, err := strconv.ParseFloat(o.cpus, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("invalid --cpus %q", o.cpus)
		}
		h.NanoCpus = int64(math.Round(n * 1e9))
	}
	h.CpuPeriod, h.CpuQuota, h.CpusetCpus = o.cpuPeriod, o.cpuQuota, o.cpuset
	if o.pidsLimit != 0 {
		h.PidsLimit = &o.pidsLimit
	}
	for _, u := range o.ulimit {
		name, v, _ := strings.Cut(u, "=")
		soft, hard, two := strings.Cut(v, ":")
		if !two {
			hard = soft
		}
		s, err1 := strconv.ParseInt(soft, 10, 64)
		h1, err2 := strconv.ParseInt(hard, 10, 64)
		if err1 != nil || err2 != nil {
			return fmt.Errorf("invalid --ulimit %q (want NAME=SOFT[:HARD])", u)
		}
		h.Ulimits = append(h.Ulimits, api.Ulimit{Name: name, Soft: s, Hard: h1})
	}
	if o.shmSize != "" {
		n, err := parseBytes(o.shmSize)
		if err != nil {
			return fmt.Errorf("invalid --shm-size %q: %w", o.shmSize, err)
		}
		h.ShmSize = n
	}
	for _, s := range o.sysctl {
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return fmt.Errorf("invalid --sysctl %q (want NAME=VALUE)", s)
		}
		if h.Sysctls == nil {
			h.Sysctls = map[string]string{}
		}
		h.Sysctls[k] = v
	}
	h.ReadonlyRootfs, h.PublishAllPorts = o.readOnly, o.publishAll
	h.Dns, h.DnsSearch, h.DnsOptions = o.dns, o.dnsSearch, o.dnsOpt
	h.GroupAdd, h.VolumesFrom = o.groupAdd, o.volumesFrom
	return nil
}

// parsePublish reads [IP:][HOSTPORT:]CONTAINERPORT[/tcp|/udp]. port has the
// protocol, like 80/tcp.
func parsePublish(p string) (ip, hostPort, port string, err error) {
	parts := strings.Split(p, ":")
	if strings.HasPrefix(p, "[") { // [::1]:8080:80
		if i := strings.LastIndex(p, "]:"); i > 0 {
			ip, parts = p[1:i], strings.Split(p[i+2:], ":")
		}
	} else if len(parts) == 3 {
		ip, parts = parts[0], parts[1:]
	}
	if len(parts) == 2 {
		hostPort, parts = parts[0], parts[1:]
	}
	if len(parts) != 1 {
		return "", "", "", fmt.Errorf("invalid --publish %q", p)
	}
	port, proto, _ := strings.Cut(parts[0], "/")
	if proto == "" {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		return "", "", "", fmt.Errorf("--publish %q: bacon publishes only TCP and UDP ports", p)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", "", "", fmt.Errorf("invalid --publish %q", p)
	}
	return ip, hostPort, port + "/" + proto, nil
}

// bindFlag turns -v into an entry of Binds: a host path (absolute, or
// relative like ./dir) is made absolute; anything else names a volume.
func bindFlag(v string) (string, error) {
	opts := ""
	if i := strings.LastIndex(v, ":"); i > 0 && !strings.ContainsAny(v[i:], `/\`) && strings.Contains(v[:i], ":/") {
		v, opts = v[:i], v[i:]
	}
	b, err := parseVolume(v)
	if err != nil {
		return "", err
	}
	host := b.Host
	if filepath.IsAbs(host) || strings.HasPrefix(host, ".") || strings.ContainsAny(host, `/\`) {
		if host, err = filepath.Abs(host); err != nil {
			return "", err
		}
	}
	return host + ":" + b.Guest + opts, nil
}

func parseVolume(v string) (container.Bind, error) {
	// HOST may contain a drive letter (C:\x:/y).
	var b container.Bind
	if strings.HasSuffix(v, ":ro") {
		b.ReadOnly = true
		v = strings.TrimSuffix(v, ":ro")
	} else {
		v = strings.TrimSuffix(v, ":rw")
	}
	i := strings.LastIndex(v, ":/")
	if i <= 0 {
		return b, fmt.Errorf("invalid volume %q (want HOST:/container/path)", v)
	}
	b.Host, b.Guest = v[:i], v[i+1:]
	return b, nil
}

// resolveEnv completes KEY without a value from this environment, like
// docker; a KEY that is not set here is left out.
func resolveEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.Contains(kv, "=") {
			out = append(out, kv)
		} else if v, ok := os.LookupEnv(kv); ok {
			out = append(out, kv+"="+v)
		}
	}
	return out
}

// readEnvFile reads KEY=VALUE lines; # starts a comment.
func readEnvFile(name string) ([]string, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		lines = append(lines, l)
	}
	return resolveEnv(lines), sc.Err()
}

// parseBytes reads sizes like docker: a number of bytes, or with b, k, m or
// g (powers of 1024).
func parseBytes(s string) (int64, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	mult := int64(1)
	s = strings.TrimSuffix(s, "b")
	if s != "" {
		switch s[len(s)-1] {
		case 'k':
			mult = 1 << 10
		case 'm':
			mult = 1 << 20
		case 'g':
			mult = 1 << 30
		case 't':
			mult = 1 << 40
		}
		if mult > 1 {
			s = s[:len(s)-1]
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, errors.New("not a size")
	}
	return int64(f * float64(mult)), nil
}

// pull fetches an image through bacon serve: with the docker CLI if there
// is one, which knows the credentials of registries, or else by itself.
func (e *engine) pull(ref, platform string) error {
	if cli := dockerCLI(); cli != "" {
		args := []string{"pull"}
		if platform != "" {
			args = append(args, "--platform", platform)
		}
		cmd := exec.Command(cli, append(args, ref)...)
		cmd.Env = append(os.Environ(), "DOCKER_HOST="+e.Host, "DOCKER_CONTEXT=")
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}
		return nil
	}
	q := url.Values{"fromImage": {ref}}
	if platform != "" {
		q.Set("platform", platform)
	}
	res, err := e.request("POST", "/images/create?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return printProgress(res.Body, os.Stderr)
}

// printProgress shows a stream of JSON messages like those of a pull.
func printProgress(r io.Reader, w io.Writer) error {
	dec := json.NewDecoder(r)
	for {
		var m struct {
			Status, ID     string
			ProgressDetail struct{ Current, Total int64 }
			Error          string
			ErrorDetail    struct{ Message string }
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return errors.New(m.Error)
		}
		prefix := ""
		if m.ID != "" {
			prefix = m.ID + ": "
		}
		if m.Status == "Downloading" && m.ProgressDetail.Total > 0 {
			fmt.Fprintf(w, "\r%sDownloading %6.1f/%6.1f MB", prefix, float64(m.ProgressDetail.Current)/1e6, float64(m.ProgressDetail.Total)/1e6)
			continue
		}
		fmt.Fprintf(w, "\r%s%-40s\n", prefix, m.Status)
	}
}

// runInProcess runs the container in this process, as bacon did before
// bacon serve took over (bacon run --in-process, for debugging).
func runInProcess(o *runOptions, ref string, cmd []string) int {
	store := openStore()
	im, err := store.Lookup(ref)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to find image '%s' locally\n", ref)
		im, err = store.Pull(ref, func(id, status string, cur, total int64) {
			if status == "Downloading" {
				fmt.Fprintf(os.Stderr, "\r%s: Downloading %6.1f/%6.1f MB", id, float64(cur)/1e6, float64(total)/1e6)
				return
			}
			fmt.Fprintf(os.Stderr, "\r%s: %-40s\n", id, status)
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon: pull:", err)
			return 125
		}
	}
	if !procname.Named() {
		if code, ok := runNamed(store.Root, procname.ForImage(ref, im.Names)); ok {
			return code
		}
	}
	spec := container.Spec{
		Image: im, ImageName: ref, Cmd: cmd, Env: resolveEnv(o.env), WorkingDir: o.workdir, User: o.user,
		Hostname: o.hostname, TTY: o.tty, ExtraHosts: o.addHost, RAM: api.DefaultMemory(),
		MemFS:  o.memfs,
		Stdout: os.Stdout, Stderr: os.Stderr,
	}
	if o.memory != "" {
		n, err := parseBytes(o.memory)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon: invalid --memory")
			return 125
		}
		spec.RAM = uint64(n)
	}
	if o.entrypoint != "\x00" {
		spec.EntrypointSet = true
		if o.entrypoint != "" {
			spec.Entrypoint = []string{o.entrypoint}
		}
	}
	spec.Publish, spec.PublishUDP = map[uint16]string{}, map[uint16]string{}
	for _, p := range o.publish {
		ip, hp, cp, err := parsePublish(p)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon:", err)
			return 125
		}
		port, proto, _ := strings.Cut(cp, "/")
		n, _ := strconv.Atoi(port)
		if ip == "" {
			ip = "127.0.0.1"
		}
		if hp == "" {
			hp = port
		}
		if proto == "udp" {
			spec.PublishUDP[uint16(n)] = net.JoinHostPort(ip, hp)
		} else {
			spec.Publish[uint16(n)] = net.JoinHostPort(ip, hp)
		}
	}
	for _, v := range o.volume {
		b, err := parseVolume(v)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bacon:", err)
			return 125
		}
		spec.Binds = append(spec.Binds, b)
	}
	if o.gpus != "" {
		spec.AddGPU()
	}
	// Capabilities as bacon serve gives them (internal/api/daemon.go).
	caps, err := kernel.ContainerCaps(o.privileged, o.capAdd, o.capDrop)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 125
	}
	spec.Caps, spec.Privileged = &caps, o.privileged
	for _, d := range o.device {
		if err := spec.AddDevice(d); err != nil {
			fmt.Fprintln(os.Stderr, "bacon:", err)
			return 125
		}
	}
	labels := map[string]string{}
	for _, l := range o.label {
		k, v, _ := strings.Cut(l, "=")
		labels[k] = v
	}
	spec.AndroidDevices(labels)
	if err := spec.SetScreen(labels[container.LabelScreen]); err != nil {
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 125
	}
	if err := spec.AndroidGPU(labels["bacon.gpu"]); err != nil {
		fmt.Fprintln(os.Stderr, "WARNING:", err)
	}
	if o.strace {
		spec.Trace = os.Stderr
	}
	if o.interactive {
		spec.Stdin = os.Stdin
	}
	restore := func() {}
	if o.tty {
		if o.interactive {
			restore = rawTerminal()
		}
		rows, cols, ok := terminalSize()
		if !ok {
			rows, cols = 24, 80
		}
		spec.Cols, spec.Rows = uint16(cols), uint16(rows)
		enableVTOutput()
	}
	c, err := container.Create(store, container.NewID(), spec)
	if err != nil {
		restore()
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 125
	}
	defer c.Close()
	if o.rm {
		defer c.Remove()
	}
	if err := c.Start(); err != nil {
		c.Remove()
		restore()
		fmt.Fprintln(os.Stderr, "bacon:", err)
		return 127
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	go func() {
		for range sigs {
			c.K.Signal(1, 2)
		}
	}()
	if c.TTY != nil {
		go func() {
			for {
				time.Sleep(250 * time.Millisecond)
				if rows, cols, ok := terminalSize(); ok {
					c.TTY.Resize(uint16(rows), uint16(cols))
				}
			}
		}()
	}
	code := c.Wait()
	restore()
	if os.Getenv("BACON_DEBUG") != "" && c.M != nil {
		uniq, saved := c.M.Mem.ImageStats()
		fmt.Fprintf(os.Stderr, "bacon: image page cache: %d unique pages, %d copies avoided (%.1f MiB saved)\n",
			uniq, saved, float64(saved)*4096/(1<<20))
		hits, loads := c.M.Mem.SharedStats()
		fmt.Fprintf(os.Stderr, "bacon: shared page cache: %d pages loaded, %d reused from it\n", loads, hits)
	}
	return code
}
