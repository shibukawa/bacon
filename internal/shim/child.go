package shim

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
	"github.com/shibukawa/bacon/internal/vm"
)

// guest is the container in the child process. Tests replace it.
type guest interface {
	start(r *startRequest) (process, error)
	exec(e container.ExecSpec) (process, error)
	files(r *startRequest, f container.FilesRequest, stdin io.Reader, stdout, stderr io.Writer) process
	signal(sig int)
	kill()
	processes() []kernel.ProcInfo
	stats() Stats
	// checkpoint returns a handle of the checkpoint file for the server
	// to take over, or 0 (see container.Checkpoint).
	checkpoint(newID string) (uintptr, error)
	// pause stops all threads of the container, or lets them go on.
	pause(on bool) error
	setLimits(l kernel.Limits)
	ports() (tcp, udp map[uint16]string)
	peerAddr() string
	setPeers([]kernel.Peer)
	// watch makes the kernel look for requests with traces for d.
	watch(d time.Duration)
	// used returns what the container used between two times (Unix ns), or
	// nil if that is not known.
	used(start, end int64) *otlp.Used
	// end stops the container and, with remove or if it was not started
	// with Keep, deletes its files.
	end(remove bool)
}

type process interface {
	pid() int
	resize(rows, cols uint16)
	killGroup()
	// done is closed when the process ended.
	done() <-chan struct{}
	// wait returns the exit code of the ended process; for the main process
	// it first waits for all others and stops the container.
	wait() int
}

// Serve is the child process. It returns the exit code.
func Serve() int {
	out := os.Stdout
	os.Stdout = os.Stderr // keep stray output away from the messages
	stdin := bufio.NewReader(os.Stdin)
	if b, err := stdin.Peek(9); err != nil || b[8] != '{' { // see conn
		fmt.Fprintln(os.Stderr, "bacon: this command is used internally by bacon serve")
		return 2
	}
	serve(stdin, out, &realGuest{}, func() {
		// The server may be gone, so nobody else ends a hanging process.
		time.AfterFunc(closeTimeout, func() { os.Exit(1) })
	})
	return 0
}

type server struct {
	conn *conn
	g    guest

	mu    sync.Mutex
	procs map[uint64]*servedProcess
	otlp  *otlp.Receiver // for all runs of the container
	relay *otlp.Receiver // for spans that a collector passes on
	sight chan kernel.Sighting
	burst chan kernel.Burst
	spans bool // the server wants them
	files httptap.Store
	dials tunnels
}

// receive makes the receivers for traces, for all runs of the container.
//
// All spans that a collector passes on come from somewhere else, perhaps even
// from the receiver that is forwarded to. So they are not forwarded.
func (s *server) receive(r *startRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = r.Spans
	if s.otlp != nil {
		return
	}
	emit := func(b otlp.Batch) {
		s.mu.Lock()
		spans := s.spans
		s.mu.Unlock()
		if !spans {
			return
		}
		for i := range b.Spans {
			if x := &b.Spans[i]; !b.Relayed {
				x.Used = s.g.used(x.Start, x.End)
			}
		}
		s.conn.send(message{Op: opSpans, Spans: &b})
	}
	s.otlp, s.relay = otlp.NewReceiver(emit), otlp.NewReceiver(emit)
	s.relay.Relay = true
	if r.ForwardTo != "" {
		s.otlp.Forward = otlp.NewForwarder(r.ForwardTo, func(err error) {
			fmt.Fprintf(os.Stderr, "bacon: traces of container %.12s are not forwarded: %v\n", r.ID, err)
		}).Add
	}
}

// hostPorts is container.Spec.HostPorts.
func (s *server) hostPorts(dst netip.AddrPort) func(net.Conn) {
	if dst.Addr() == kernel.RelayAddr {
		return s.relay.Port(dst.Port())
	}
	return s.otlp.Port(dst.Port())
}

type servedProcess struct {
	proc  process // nil until started
	main  bool
	files bool // copies files; does not end with the container
	in    *receiver
	out   *sender
}

// serve handles messages until in ends, then ends the container. closing is
// called in between.
func serve(in io.Reader, out io.Writer, g guest, closing func()) {
	s := &server{conn: &conn{w: out}, g: g, procs: map[uint64]*servedProcess{}, sight: make(chan kernel.Sighting, maxSights), burst: make(chan kernel.Burst, maxBursts)}
	s.dials.c = s.conn
	go pass(s.conn, s.sight, func(l []kernel.Sighting) message { return message{Op: opSeen, Seen: l} })
	go pass(s.conn, s.burst, func(l []kernel.Burst) message { return message{Op: opFlow, Flow: l} })
	s.files.Found = func(f httptap.File) { s.conn.send(message{Op: opKept, Kept: &f}) }
	// Signals and resizes take locks of the kernel. The loop below must go on
	// in any case to notice the end of the server.
	control := make(chan func(), 256)
	defer close(control)
	go func() {
		for f := range control {
			f()
		}
	}()
	r := bufio.NewReader(in)
	remove := false
	for {
		m, err := receive(r)
		if err != nil {
			break
		}
		if m.ID&dialID != 0 {
			s.dials.handle(m)
			continue
		}
		s.mu.Lock()
		p := s.procs[m.ID]
		var proc process
		if p != nil {
			proc = p.proc
		}
		s.mu.Unlock()
		var f func()
		switch m.Op {
		case opStart, opExec, opFiles:
			go s.run(m)
		case opTop:
			go func() { s.conn.send(message{Op: opReply, ID: m.ID, Procs: g.processes()}) }()
		case opStats:
			go func() {
				st := g.stats()
				s.conn.send(message{Op: opReply, ID: m.ID, Stats: &st})
			}()
		case opCheckpoint:
			go s.checkpoint(m)
		case opPause, opUnpause:
			go s.pause(m)
		case opLimits:
			if m.Limits != nil {
				f = func() { g.setLimits(*m.Limits) }
			}
		case opPorts:
			go func() {
				tcp, udp := g.ports()
				s.conn.send(message{Op: opReply, ID: m.ID, Ports: tcp, UDPPorts: udp})
			}()
		case opUsed:
			go func() {
				r := message{Op: opReply, ID: m.ID}
				for _, x := range m.Times {
					r.Used = append(r.Used, g.used(x[0], x[1]))
				}
				s.conn.send(r)
			}()
		case opSignal:
			f = func() { g.signal(m.Signal) }
		case opKill:
			f = g.kill
		case opPeers:
			f = func() { g.setPeers(m.Peers) }
		case opWatch:
			f = func() { g.watch(watchTime) }
		case opKeep:
			// Here, not in control: an opContent that comes after it must
			// not find the files still there (content runs at once).
			if m.Dir == "" {
				s.files.Forget()
			} else {
				s.files.Keep(m.Dir, m.Contents)
			}
		case opContent:
			go s.content(m)
		case opRemove:
			remove = true
		case opResize:
			if proc != nil {
				f = func() { proc.resize(m.Rows, m.Cols) }
			}
		case opKillGroup:
			if proc != nil {
				go proc.killGroup()
			}
		case opData:
			if p != nil {
				p.in.push(chunk{0, m.Data})
			}
		case opEOF:
			if p != nil {
				p.in.finish()
			}
		case opAck:
			if p != nil {
				p.out.ack(m.Size)
			}
		case opClose:
			if p != nil {
				p.out.stop()
			}
		}
		if f != nil {
			select {
			case control <- f:
			default: // the kernel hangs
			}
		}
	}
	closing()
	s.dials.end()
	s.stopOutput(false)
	s.stopFiles()
	g.end(remove)
}

func (s *server) content(m message) {
	r := message{Op: opReply, ID: m.ID}
	b, ok := s.files.Content(m.File)
	if !ok || m.Size > len(b) {
		r.Error = "the file is not in memory"
	} else {
		r.Size, r.Data = len(b), b[m.Size:min(len(b), m.Size+maxChunk)]
	}
	s.conn.send(r)
}

// checkpoint stops all threads of the container for a moment. That would fail
// with one that waits for a slow reader of its output.
func (s *server) checkpoint(m message) {
	s.freeOutput(true)
	h, err := s.g.checkpoint(m.NewID)
	s.freeOutput(false)
	r := message{Op: opReply, ID: m.ID, Handle: uint64(h)}
	if err != nil {
		r.Error = err.Error()
	}
	s.conn.send(r)
}

// pause stops or continues the container. As with checkpoint, no thread may
// wait for a slow reader meanwhile.
func (s *server) pause(m message) {
	s.freeOutput(true)
	err := s.g.pause(m.Op == opPause)
	s.freeOutput(false)
	r := message{Op: opReply, ID: m.ID}
	if err != nil {
		r.Error = err.Error()
	}
	s.conn.send(r)
}

func (s *server) freeOutput(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.procs {
		p.out.setFree(on)
	}
}

// stopOutput makes writes of the container fail. Threads that wait for a slow
// reader could not be ended otherwise.
func (s *server) stopOutput(execOnly bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.procs {
		if !execOnly || !p.main && !p.files {
			p.out.stop()
		}
	}
}

// stopFiles ends the input of copies into the container, which would wait for
// the server forever.
func (s *server) stopFiles() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.procs {
		if p.files {
			p.in.finish()
		}
	}
}

// run starts a process and reports its end.
func (s *server) run(m message) {
	p := &servedProcess{main: m.Op == opStart, files: m.Op == opFiles, in: newReceiver(s.conn, m.ID), out: newSender(s.conn, m.ID)}
	s.mu.Lock()
	s.procs[m.ID] = p
	s.mu.Unlock()
	var stdin io.Reader
	if m.Stdin {
		stdin = p.in
	}
	stdout, stderr := streamWriter{p.out, 1}, streamWriter{p.out, 2}
	var proc process
	var err error
	if m.Start != nil && m.Start.Trace {
		m.Start.Spec.Trace = os.Stderr
		if m.Start.Spec.TraceOutput {
			m.Start.Spec.Trace = stderr
		}
	}
	if p.main {
		sp := &m.Start.Spec
		sp.Stdin, sp.Stdout, sp.Stderr = stdin, stdout, stderr
		sp.NewTap = func(from netip.Addr) kernel.Tap {
			if c := s.files.Follow(from); c != nil {
				return c
			}
			return nil
		}
		sp.Docker = func(c net.Conn) { s.dials.dial(DialDocker, c) }
		sp.LocationDial = func(c net.Conn) { s.dials.dial(DialLocation, c) }
		if runtime.GOOS == "windows" {
			// The restricted token may open neither (see container/media.go);
			// on macOS the shim has its own permission for them.
			sp.CameraDial = func(c net.Conn) { s.dials.dial(DialCamera, c) }
			sp.MicDial = func(c net.Conn) { s.dials.dial(DialMic, c) }
		}
		sp.HostDial = s.dials.dial
		if m.Start.Spans || m.Start.ForwardTo != "" {
			s.receive(m.Start)
			sp.HostPorts = s.hostPorts
			sp.OnSighting = func(x kernel.Sighting) {
				select {
				case s.sight <- x:
				default:
				}
			}
			sp.OnBurst = func(x kernel.Burst) {
				select {
				case s.burst <- x:
				default:
				}
			}
		}
		proc, err = s.g.start(m.Start)
	} else if p.files {
		proc = s.g.files(m.Start, *m.Files, stdin, stdout, stderr)
	} else {
		m.Exec.Stdin, m.Exec.Stdout, m.Exec.Stderr = stdin, stdout, stderr
		proc, err = s.g.exec(*m.Exec)
	}
	forget := func() {
		p.in.finish() // ends its reader
		p.out.stop()
		s.mu.Lock()
		delete(s.procs, m.ID)
		s.mu.Unlock()
	}
	if err != nil {
		forget()
		s.conn.send(message{Op: opReply, ID: m.ID, Error: err.Error()})
		return
	}
	s.mu.Lock()
	p.proc = proc
	s.mu.Unlock()
	r := message{Op: opReply, ID: m.ID, PID: proc.pid()}
	if p.main {
		r.Addr = s.g.peerAddr()
	}
	s.conn.send(r)
	<-proc.done()
	if p.main {
		s.stopOutput(true) // all others are being killed
	}
	code := proc.wait()
	forget()
	exit := message{Op: opExit, ID: m.ID, Code: code}
	if o, ok := proc.(interface{ oomKilled() bool }); ok {
		exit.OOM = o.oomKilled()
	}
	s.conn.send(exit)
}

// realGuest runs a container.Container.
type realGuest struct {
	// Read-locked while the kernel is in use, so that it is not torn down.
	mu    sync.RWMutex
	store *image.Store
	c     *container.Container // with its files; stays after a stop, except with Spec.MemFS

	keep     bool      // the files outlive this process
	lock     io.Closer // on the container's directory, with keep
	confined bool      // package lockdown, before the first run
	stopped  bool      // the last run is over
	unsaved  bool      // the container ran since its tree was saved
}

func (g *realGuest) start(r *startRequest) (process, error) {
	vm.UseToken(r.Hypervisor)
	defer vm.DropToken() // if that did not come so far
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.c == nil {
		if err := g.open(r); err != nil {
			return nil, err
		}
		if r.Restore {
			g.stopped, g.unsaved = false, true
			return newMainProcess(g), nil
		}
	} else {
		if err := useHostFiles(r.Spec.Binds); err != nil {
			return nil, err
		}
		g.c.Spec = r.Spec
	}
	if err := g.c.Start(); err != nil {
		return nil, err
	}
	g.stopped, g.unsaved = false, true
	return newMainProcess(g), nil
}

// open sets g.c; with r.Restore it runs then. The process is confined
// before. The caller holds g.mu.
func (g *realGuest) open(r *startRequest) error {
	store, err := image.Open(r.Root)
	if err != nil {
		return err
	}
	if r.Cache != "" {
		store.Cache = r.Cache // the child's environment may not say
	}
	g.store = store
	if err := useHostFiles(r.Spec.Binds); err != nil {
		return err
	}
	if !g.confined {
		if err := container.Confine(store, r.ID, r.Spec.Binds, nil, r.Spec.Uses()); err != nil {
			return err
		}
		g.confined = true
	}
	if r.Keep && g.lock == nil {
		// The process of an earlier server may still be saving.
		if g.lock, err = lockContainer(r.Root, r.ID); err != nil {
			return err
		}
		g.keep = true
	}
	var c *container.Container
	switch {
	case r.Restore:
		var ck *os.File
		if r.Checkpoint != 0 {
			ck = os.NewFile(uintptr(r.Checkpoint), container.CheckpointPath(store, r.ID))
		}
		c, err = container.Restore(store, r.ID, r.Spec, ck)
	case g.keep:
		c, err = container.Open(store, r.ID, r.Spec)
	default:
		c, err = container.Create(store, r.ID, r.Spec)
	}
	if err != nil {
		return err
	}
	g.c = c
	return nil
}

// running returns the kernel if the container runs. The caller holds g.mu.
func (g *realGuest) running() *kernel.Kernel {
	if g.c == nil || g.c.M == nil || g.c.K == nil || !g.c.K.Running() {
		return nil
	}
	return g.c.K
}

func (g *realGuest) exec(e container.ExecSpec) (process, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.running() == nil {
		return nil, errors.New("container is not running")
	}
	p, tty, err := g.c.Exec(e)
	if err != nil {
		return nil, err
	}
	return &execProcess{p, tty, g.c.K}, nil
}

func (g *realGuest) signal(sig int) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		k.Signal(1, sig)
	}
}

func (g *realGuest) kill() {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		k.Kill()
	}
}

func (g *realGuest) processes() []kernel.ProcInfo {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		return k.Processes()
	}
	return nil
}

func (g *realGuest) stats() (s Stats) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		s.Usage = k.Usage()
		s.Used, s.Limit = uint64(g.c.M.Mem.Used())*4096, g.c.M.Mem.Size
	}
	return s
}

func (g *realGuest) watch(d time.Duration) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		k.Watch(d)
	}
}

func (g *realGuest) used(start, end int64) *otlp.Used {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		if u, ok := k.UsedIn(start, end); ok {
			return (*otlp.Used)(&u)
		}
	}
	return nil
}

func (g *realGuest) checkpoint(newID string) (uintptr, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.running() == nil {
		return 0, errors.New("container is not running")
	}
	return g.c.Checkpoint(g.store, newID)
}

func (g *realGuest) pause(on bool) error {
	g.mu.RLock()
	defer g.mu.RUnlock()
	k := g.running()
	if k == nil {
		return errors.New("container is not running")
	}
	if on {
		return k.Pause()
	}
	k.Unpause()
	return nil
}

func (g *realGuest) setLimits(l kernel.Limits) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		k.SetLimits(l)
	}
}

func (g *realGuest) ports() (tcp, udp map[uint16]string) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		return k.NetConfig().PublishedAddrs()
	}
	return nil, nil
}

func (g *realGuest) peerAddr() string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		return k.NetConfig().PeerAddr()
	}
	return ""
}

func (g *realGuest) setPeers(peers []kernel.Peer) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if k := g.running(); k != nil {
		k.NetConfig().SetPeers(peers)
	}
}

// save writes the tree of the stopped container if it ran since the last time.
// The caller holds g.mu.
func (g *realGuest) save() {
	if !g.keep || g.c == nil || g.c.Spec.MemFS || !g.stopped || !g.unsaved {
		return
	}
	if err := g.c.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "bacon: container %.12s: cannot save its files: %v\n", g.c.ID, err)
		return
	}
	g.unsaved = false
}

func (g *realGuest) end(remove bool) {
	g.mu.RLock()
	var k *kernel.Kernel
	if g.c != nil && g.c.M != nil {
		k = g.c.K
	}
	g.mu.RUnlock()
	if k != nil {
		k.Kill()
		k.Wait()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	remove = remove || !g.keep
	if g.c != nil {
		g.c.Stop()
		g.stopped = true
		if !remove {
			g.save()
			// Much faster than leaving it to the end of the process.
			g.c.Root.FS.CloseFiles()
		}
		g.c.Close()
	}
	if g.lock != nil {
		g.lock.Close()
	}
	if remove && g.c != nil {
		g.c.Remove()
	}
}

type execProcess struct {
	p   *kernel.Process
	tty *kernel.TTY
	k   *kernel.Kernel
}

func (p *execProcess) pid() int { return p.p.PID }

func (p *execProcess) resize(rows, cols uint16) {
	if p.tty != nil {
		p.tty.Resize(rows, cols)
	}
}

func (p *execProcess) killGroup() { p.k.KillGroup(p.p) }

func (p *execProcess) done() <-chan struct{} { return p.p.Done }
func (p *execProcess) wait() int             { return p.p.ExitCode() }

type mainProcess struct {
	execProcess
	g    *realGuest
	ooms uint64 // OOMKills when it started (a restored kernel counts on)
}

func newMainProcess(g *realGuest) *mainProcess {
	k := g.c.K
	return &mainProcess{execProcess{g.c.Init, g.c.TTY, k}, g, k.OOMKills()}
}

// oomKilled reports whether memory ran out in the run, as Docker's
// State.OOMKilled does: a process of the container was killed for it.
func (p *mainProcess) oomKilled() bool { return p.k.OOMKills() > p.ooms }

func (p *mainProcess) done() <-chan struct{} { return p.k.Done() }

func (p *mainProcess) wait() int {
	// An exec may have started its process after the end of the container
	// killed the others. No more can start once it is out of the way.
	p.g.mu.Lock()
	p.k.Kill()
	p.g.mu.Unlock()
	code := p.k.Wait()
	p.g.mu.Lock()
	if p.g.c.Spec.MemFS { // its files end with the run and free their memory
		p.g.c.Close()
		p.g.c = nil
	} else {
		// The files stay for the next start; the kernel and what only it
		// holds (tmpfs, as Android's /data) go, as on Linux at a stop.
		p.g.c.Release()
		p.g.stopped = true
	}
	p.g.mu.Unlock()
	go func() { // nobody has to wait for it; see end
		p.g.mu.Lock()
		p.g.save()
		p.g.mu.Unlock()
		debug.FreeOSMemory() // the process stays until the container is removed
	}()
	return code
}
