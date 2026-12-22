package kernel

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/duplex"
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/nest"
	"github.com/shibukawa/bacon/internal/vfs"
)

// A Docker daemon needs namespaces, overlay file systems and iptables, which
// this kernel does not have. So when a program in a privileged container
// starts dockerd, the process exists as usual, with its signals, PID file and
// sockets, but it runs the code below in place of the program. bacon serve
// runs the containers (see package nest).

// builtinFor returns what runs in place of the program exe, or nil.
func (t *Thread) builtinFor(exe string, argv []string) func(*Thread) int {
	if t.P.k.HostDial == nil || path.Base(exe) != "dockerd" || len(argv) == 0 {
		return nil
	}
	for _, a := range argv[1:] {
		switch a {
		case "-v", "--version", "-h", "--help", "--validate", "--install-service":
			return nil // the program itself can do that
		}
	}
	return (*Thread).runDockerd
}

// dockerdOptions are those of dockerd that matter here. All others are ignored:
// they concern how Docker runs containers.
type dockerdOptions struct {
	hosts                []string
	pidFile, group       string
	tls, verify          bool
	caFile, crt, keyFile string
	config               string
}

func parseDockerd(args []string, readFile func(string) ([]byte, error)) (o dockerdOptions, err error) {
	o = dockerdOptions{pidFile: "/var/run/docker.pid", group: "docker", config: "/etc/docker/daemon.json",
		caFile: "/root/.docker/ca.pem", crt: "/root/.docker/cert.pem", keyFile: "/root/.docker/key.pem"}
	configSet := false
	var tlsSet *bool
	set := func(name, v string) {
		on := v != "false" && v != "0"
		switch name {
		case "host", "H":
			o.hosts = append(o.hosts, v)
		case "pidfile", "p":
			o.pidFile = v
		case "group", "G":
			o.group = v
		case "config-file":
			o.config, configSet = v, true
		case "tls":
			tlsSet = &on
		case "tlsverify":
			o.verify = on
		case "tlscacert":
			o.caFile = v
		case "tlscert":
			o.crt = v
		case "tlskey":
			o.keyFile = v
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		var name string
		if n, ok := strings.CutPrefix(a, "--"); ok {
			name = n
		} else if len(a) > 1 && a[0] == '-' {
			name = a[1:2]
			if rest := strings.TrimPrefix(a[2:], "="); rest != "" { // -Hunix:///x
				set(name, rest)
				continue
			}
		} else {
			continue // the value of an option that is ignored
		}
		name, v, ok := strings.Cut(name, "=")
		if ok {
			set(name, v)
			continue
		}
		switch name {
		case "tls", "tlsverify":
			set(name, "true")
		case "host", "H", "pidfile", "p", "group", "G", "config-file", "tlscacert", "tlscert", "tlskey":
			if i++; i == len(args) {
				return o, fmt.Errorf("flag needs an argument: %s", a)
			}
			set(name, args[i])
		}
	}
	b, err := readFile(o.config)
	if err != nil && configSet {
		return o, fmt.Errorf("unable to configure the Docker daemon with file %s: %v", o.config, err)
	}
	if err == nil && len(strings.TrimSpace(string(b))) > 0 {
		var c struct {
			Hosts     []string `json:"hosts"`
			PidFile   string   `json:"pidfile"`
			Group     *string  `json:"group"`
			TLS       *bool    `json:"tls"`
			TLSVerify *bool    `json:"tlsverify"`
			CACert    string   `json:"tlscacert"`
			Cert      string   `json:"tlscert"`
			Key       string   `json:"tlskey"`
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return o, fmt.Errorf("unable to configure the Docker daemon with file %s: %v", o.config, err)
		}
		if len(c.Hosts) > 0 && len(o.hosts) > 0 {
			return o, fmt.Errorf("unable to configure the Docker daemon with file %s: the following directives are specified both as a flag and in the configuration file: hosts", o.config)
		}
		o.hosts = append(o.hosts, c.Hosts...)
		for _, x := range []struct {
			to *string
			v  string
		}{{&o.pidFile, c.PidFile}, {&o.caFile, c.CACert}, {&o.crt, c.Cert}, {&o.keyFile, c.Key}} {
			if x.v != "" {
				*x.to = x.v
			}
		}
		if c.Group != nil {
			o.group = *c.Group
		}
		if tlsSet == nil {
			tlsSet = c.TLS
		}
		if c.TLSVerify != nil {
			o.verify = *c.TLSVerify
		}
	}
	// As in Docker, verification implies TLS, whatever --tls says.
	o.tls = o.verify || tlsSet != nil && *tlsSet
	if len(o.hosts) == 0 {
		o.hosts = []string{"unix:///var/run/docker.sock"}
	}
	return o, nil
}

// dockerdRun is a running dockerd.
type dockerdRun struct {
	k   *Kernel
	ctl *nest.Conn

	mu     sync.Mutex
	ready  bool
	err    error // why bacon serve ended the connection
	over   bool
	closed bool
	lns    map[string]func() // published ports
	wake   chan struct{}
}

func (t *Thread) runDockerd() int {
	p, k := t.P, t.P.k
	logf := func(level, format string, args ...any) {
		f, err := p.FDs.Get(2)
		if err != nil {
			return
		}
		defer f.DecRef()
		line := fmt.Sprintf("time=%q level=%s msg=%q\n", time.Now().UTC().Format(time.RFC3339Nano), level, fmt.Sprintf(format, args...))
		f.Ops.Write(t, f, []byte(line))
	}
	fail := func(err error) int {
		logf("fatal", "failed to start daemon: %v", err)
		return 1
	}
	// dockerd handles these signals; see stopSignal.
	p.Sig.mu.Lock()
	for _, sig := range []int{SIGHUP, SIGINT, SIGQUIT, SIGTERM, SIGUSR1, SIGUSR2, SIGPIPE} {
		p.Sig.act[sig-1].Handler = sigIgn + 1
	}
	p.Sig.mu.Unlock()
	t.sigmask.Store(0)
	if p.creds().EUID != 0 {
		return fail(errors.New("dockerd needs to be started with root privileges. To run dockerd in rootless mode as an unprivileged user, see https://docs.docker.com/go/rootless/"))
	}
	o, err := parseDockerd(p.Argv[1:], k.readFile)
	if err != nil {
		return fail(err)
	}
	var tc *tls.Config
	if o.tls {
		if tc, err = o.tlsConfig(k.readFile); err != nil {
			return fail(err)
		}
	}
	if o.pidFile != "" {
		if b, err := k.readFile(o.pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid != p.PID && k.Process(pid) != nil {
				return fail(fmt.Errorf("process with PID %d is still running", pid))
			}
		}
		if err := k.writeFile(o.pidFile, []byte(strconv.Itoa(p.PID)), 0o644); err != nil {
			return fail(err)
		}
		defer k.removeFile(o.pidFile)
	}
	k.dockerds.Add(1)
	defer k.dockerds.Add(-1)
	logf("info", "Starting up: bacon runs the containers of this daemon, not dockerd")

	guest, host := duplex.Pipe(nest.Control)
	go k.HostDial(nest.Control, host)
	defer guest.Close()
	r := &dockerdRun{k: k, ctl: nest.NewConn(guest), lns: map[string]func(){}, wake: make(chan struct{}, 1)}
	go r.receive()
	defer r.closeAll()
	stopping := false
	state := func() (ready, over bool, err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.ready, r.over, r.err
	}
	// wait returns true when until does, and false if dockerd has to end.
	wait := func(until func() bool) bool {
		for !until() {
			if t.Block(r.wake, -1) != EINTR {
				continue
			}
			if t.kill.Load() {
				return false
			}
			if t.stopSignal() && !stopping {
				return false
			}
		}
		return true
	}
	if !wait(func() bool { ready, over, _ := state(); return ready || over }) {
		return 0
	}
	if ready, _, err := state(); !ready {
		return fail(err)
	}
	for _, h := range o.hosts {
		stop, shown, err := k.listenDocker(h, o, tc)
		if err != nil {
			return fail(fmt.Errorf("failed to load listeners: %w", err))
		}
		defer stop()
		defer logf("info", "stopped listening on %s", shown)
		if strings.HasPrefix(h, "tcp://") && tc == nil {
			logf("warning", "Binding to an IP address without --tlsverify is insecure and gives root access on this container to everyone who has access to your network. host=%q", h)
		}
		logf("info", "API listen on %s", shown)
	}
	logf("info", "Daemon has completed initialization")
	ended := func() bool { _, over, _ := state(); return over }
	if wait(ended) {
		_, _, err := state()
		logf("fatal", "bacon serve ended the daemon: %v", err)
		return 1
	}
	if t.kill.Load() {
		return 0
	}
	logf("info", "Processing signal: stopping the containers")
	stopping = true
	r.ctl.Send(nest.Message{Stop: true})
	wait(ended)
	logf("info", "Daemon shutdown complete")
	return 0
}

// stopSignal takes the pending signals of a builtin and reports whether one
// asks it to end.
func (t *Thread) stopSignal() bool {
	stop := false
	for {
		if t.P.stoppedFlag.Load() {
			t.waitWhileStopped(0)
		}
		si, ok := t.pending.pop(0)
		if !ok {
			si, ok = t.P.sharedPending.pop(0)
		}
		if !ok {
			return stop
		}
		switch si.Signo {
		case SIGINT, SIGTERM, SIGQUIT:
			stop = true
		case SIGSTOP, SIGTSTP, SIGTTIN, SIGTTOU:
			t.P.groupStop(si.Signo)
		}
	}
}

// receive does what bacon serve asks for.
func (r *dockerdRun) receive() {
	for {
		m, err := r.ctl.Receive()
		if err == nil && m.Error != "" {
			err = errors.New(m.Error)
		}
		if err != nil {
			if err == io.EOF {
				err = errors.New("it has ended")
			}
			r.mu.Lock()
			r.over, r.err = true, err
			r.mu.Unlock()
			r.notify()
			return
		}
		switch {
		case m.Ready:
			r.mu.Lock()
			r.ready = true
			r.mu.Unlock()
			r.notify()
		case m.Listen != "":
			a := nest.Message{ID: m.ID}
			if err := r.listen(m.Listen); err == EADDRINUSE {
				a.Error = "address already in use"
			} else if err == EADDRNOTAVAIL {
				a.Error = "cannot assign requested address"
			} else if err != nil {
				a.Error = err.Error()
			}
			r.ctl.Send(a)
		case m.Close != "":
			r.mu.Lock()
			stop := r.lns[m.Close]
			delete(r.lns, m.Close)
			r.mu.Unlock()
			if stop != nil {
				stop()
			}
		}
	}
}

func (r *dockerdRun) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// listen publishes a port of a container at an address of this one.
func (r *dockerdRun) listen(addr string) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("the daemon is ending")
	}
	stop, err := r.k.ServeTCP(ap, func(c net.Conn) { r.k.HostDial(nest.Port(addr), c) })
	if err == nil {
		r.lns[addr] = stop
	}
	return err
}

func (r *dockerdRun) closeAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, stop := range r.lns {
		stop()
	}
	r.lns = nil
}

// listenDocker serves the API at a host as dockerd -H takes it, and returns
// how logs show it.
func (k *Kernel) listenDocker(h string, o dockerdOptions, tc *tls.Config) (stop func(), shown string, err error) {
	serve := func(c net.Conn) { k.HostDial(nest.API, c) }
	proto, addr, ok := strings.Cut(h, "://")
	if !ok {
		proto, addr = "tcp", h
	}
	switch proto {
	case "fd": // socket activation by systemd
		addr = "/var/run/docker.sock"
		fallthrough
	case "unix":
		if addr == "" {
			addr = "/var/run/docker.sock"
		}
		if err := k.mkdirAll(path.Dir(addr)); err != nil {
			return nil, "", fmt.Errorf("%s: %w", addr, err)
		}
		n, err := k.serveUnix(addr, 0o660, k.groupID(o.group), serve)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", addr, err)
		}
		return func() { k.removeSocket(addr, n) }, addr, nil
	case "tcp":
		host, port, err := net.SplitHostPort(addr)
		if err != nil { // without a port
			host, port = strings.Trim(addr, "[]"), ""
		}
		if port == "" {
			port = "2375"
			if tc != nil {
				port = "2376"
			}
		}
		switch host {
		case "", "localhost":
			host = "127.0.0.1"
		}
		ap, err := netip.ParseAddrPort(net.JoinHostPort(host, port))
		if err != nil {
			return nil, "", err
		}
		if tc != nil {
			plain := serve
			serve = func(c net.Conn) { plain(tls.Server(c, tc)) }
		}
		stop, err := k.ServeTCP(ap, serve)
		if err != nil {
			return nil, "", fmt.Errorf("can't create TCP listener on %s: %w", ap, err)
		}
		return stop, ap.String(), nil
	}
	return nil, "", fmt.Errorf("invalid bind address (%s)", h)
}

func (o dockerdOptions) tlsConfig(readFile func(string) ([]byte, error)) (*tls.Config, error) {
	read := func(p string) ([]byte, error) {
		b, err := readFile(p)
		if err != nil {
			return nil, fmt.Errorf("could not load X509 key pair: %s: %w", p, err)
		}
		return b, nil
	}
	crt, err := read(o.crt)
	if err != nil {
		return nil, err
	}
	key, err := read(o.keyFile)
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(crt, key)
	if err != nil {
		return nil, fmt.Errorf("could not load X509 key pair: %w", err)
	}
	c := &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	if o.verify {
		ca, err := read(o.caFile)
		if err != nil {
			return nil, err
		}
		c.ClientCAs, c.ClientAuth = x509.NewCertPool(), tls.RequireAndVerifyClientCert
		if !c.ClientCAs.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("no CA certificate in %s", o.caFile)
		}
	}
	return c, nil
}

// groupID returns the number of a group of the container, or 0.
func (k *Kernel) groupID(name string) uint32 {
	if n, err := strconv.ParseUint(name, 10, 32); err == nil {
		return uint32(n)
	}
	b, _ := k.readFile("/etc/group")
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Split(line, ":"); len(f) >= 3 && f[0] == name && name != "" {
			if n, err := strconv.ParseUint(f[2], 10, 32); err == nil {
				return uint32(n)
			}
		}
	}
	return 0
}

// readFile reads a small file of the container.
func (k *Kernel) readFile(p string) ([]byte, error) { return k.readFileUpTo(p, 1<<20) }

// readFileUpTo reads a file of the container of up to limit bytes.
func (k *Kernel) readFileUpTo(p string, limit int64) ([]byte, error) {
	w := vfs.Walker{Root: k.Root}
	n, err := w.Lookup(k.Root, p, true)
	if err != nil {
		return nil, err
	}
	if !n.IsReg() || n.Contents() == nil {
		return nil, EINVAL
	}
	size := n.Size()
	if size > limit {
		return nil, EFBIG
	}
	b := make([]byte, size)
	m, err := n.Contents().ReadAt(b, 0)
	if err == io.EOF {
		err = nil
	}
	return b[:m], err
}

func (k *Kernel) writeFile(p string, data []byte, mode uint32) error {
	if err := k.mkdirAll(path.Dir(p)); err != nil {
		return err
	}
	return k.WriteFile(p, data, mode)
}

func (k *Kernel) removeFile(p string) {
	w := vfs.Walker{Root: k.Root}
	if dir, name, child, err := w.LookupParent(k.Root, p); err == nil && child != nil {
		dir.Unlink(name)
	}
}

// mkdirAll makes the directory p of root and those above it that are missing.
func (k *Kernel) mkdirAll(p string) error {
	w := vfs.Walker{Root: k.Root}
	n, err := w.Lookup(k.Root, p, true)
	if err == nil {
		if !n.IsDir() {
			return ENOTDIR
		}
		return nil
	}
	if p == "/" || p == "." {
		return err
	}
	if err := k.mkdirAll(path.Dir(p)); err != nil {
		return err
	}
	dir, name, child, err := w.LookupParent(k.Root, p)
	if err != nil {
		return err
	}
	if child != nil { // a link to nowhere
		return EEXIST
	}
	_, err = dir.Create(name, S_IFDIR|0o755, 0, 0)
	return err
}
