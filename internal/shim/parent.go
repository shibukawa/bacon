package shim

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/hostos"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/duplex"
	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/lockdown"
	"github.com/shibukawa/bacon/internal/otlp"
	"github.com/shibukawa/bacon/internal/procname"
)

// Command starts a process that calls Serve. Empty means this program with
// the argument "shim"; tests set it.
var Command []string

// closeTimeout is how long the child may take to save or remove its container.
const closeTimeout = 30 * time.Second

// crashCode is the exit code of processes whose shim died.
const crashCode = 255

// Shim is the process of one container.
type Shim struct {
	root, id string
	keep     bool
	conn     *conn
	cmd      *exec.Cmd
	stdin    io.Closer
	stderr   *hostos.TailWriter
	files    hostFiles
	unmark   func()        // see container.Started
	dead     chan struct{} // closed when the process is gone

	mu     sync.Mutex
	lastID uint64
	ran    bool // guest code ran in the process
	calls  map[uint64]chan message
	procs  map[uint64]*Process
	err    error // why no more requests are possible
	spans  func(otlp.Batch)

	sightings func([]kernel.Sighting)
	bursts    func([]kernel.Burst)
	forwardTo string
	onFile    func(httptap.File)
	onDial    func(string, *duplex.Conn)
	dials     tunnels
}

// OnDial makes f answer the connections that the container opens to the server,
// from the next Start on. what is one of the Dial constants; f owns c.
func (s *Shim) OnDial(f func(what string, c *duplex.Conn)) {
	s.mu.Lock()
	s.onDial = f
	s.mu.Unlock()
}

// OnSpans makes the container receive traces from its programs, from the next
// Start on, and passes them to f. f must not block.
func (s *Shim) OnSpans(f func(otlp.Batch)) {
	s.mu.Lock()
	s.spans = f
	s.mu.Unlock()
}

// ForwardTo makes the process of the container also send the traces to url (see
// otlp.ForwardURL), from the next Start on.
func (s *Shim) ForwardTo(url string) {
	s.mu.Lock()
	s.forwardTo = url
	s.mu.Unlock()
}

// UsedIn returns what the container used in some times, as starts and ends in
// Unix ns. Those that are not known are nil.
func (s *Shim) UsedIn(times [][2]int64) ([]*otlp.Used, error) {
	r, err := s.call(message{Op: opUsed, Times: times}, nil)
	if err == nil && len(r.Used) != len(times) {
		err = errors.New("the process of the container gave a wrong answer")
	}
	return r.Used, err
}

func (s *Shim) onSpans() func(otlp.Batch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spans
}

// Process is a process in the container that was started from the server.
type Process struct {
	s     *Shim
	id    uint64
	in    *sender
	out   *receiver
	ended chan struct{} // closed on exit, before all output is written
	done  chan struct{}

	PID      int
	PeerAddr string // of the main process: where other containers connect (kernel.Peer)

	code int
	oom  bool
	err  error
}

// Label says how the process of a container appears in process lists.
type Label struct {
	Exe  string   // see procname.Exe
	Args []string // additional arguments, ignored by the process
	// Version, when set, puts the program at a path of that version
	// (procname.StableExe) instead of one of the build.
	Version string
}

// Launch starts the process for container id, whose files are in the image
// store at root. With keep the files outlive the process and the server until
// Close or Remove; else they are deleted at the end in any case.
func Launch(root, id string, keep bool, l Label) (*Shim, error) {
	argv := Command
	if len(argv) == 0 {
		exe, err := procname.Exe(root, l.Exe)
		if l.Version != "" {
			exe, err = procname.StableExe(root, l.Exe, l.Version)
		}
		if err != nil {
			return nil, err
		}
		argv = append([]string{exe, "shim"}, l.Args...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	// Ctrl+C in a console must reach only the server.
	hostos.Detach(cmd)
	s := &Shim{
		root: root, id: id, keep: keep, cmd: cmd, stderr: &hostos.TailWriter{W: os.Stderr}, dead: make(chan struct{}),
		calls: map[uint64]chan message{}, procs: map[uint64]*Process{},
	}
	cmd.Stderr = s.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	prepared, err := container.Prepare(cmd, root, id, nil)
	if err != nil {
		return nil, err
	}
	defer prepared()
	if err := s.files.prepare(cmd); err != nil {
		return nil, fmt.Errorf("start container process: %w", err)
	}
	if err := cmd.Start(); err != nil {
		s.files.abandon()
		return nil, fmt.Errorf("start container process: %w", err)
	}
	if s.unmark, err = container.Started(cmd.Process.Pid); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		s.files.abandon()
		return nil, err
	}
	s.files.serve(cmd.Process.Pid)
	s.stdin, s.conn = stdin, &conn{w: stdin}
	s.dials.c = s.conn
	go s.read(stdout)
	return s, nil
}

// PID is the Windows process ID.
func (s *Shim) PID() int { return s.cmd.Process.Pid }

// Dead reports whether the process is gone.
func (s *Shim) Dead() bool {
	select {
	case <-s.dead:
		return true
	default:
		return false
	}
}

func (s *Shim) read(stdout io.Reader) {
	r := bufio.NewReaderSize(stdout, maxChunk)
	var err error
	for {
		var m message
		if m, err = receive(r); err != nil {
			break
		}
		s.handle(m)
	}
	if !errors.Is(err, io.EOF) {
		s.cmd.Process.Kill() // it would block writing to us
	}
	werr := s.cmd.Wait()
	s.unmark()
	s.stdin.Close()
	if !s.keep {
		// Normally the child has deleted it. Nothing can use it any more.
		os.RemoveAll(containerDir(s.root, s.id))
	}

	s.mu.Lock()
	s.err = fmt.Errorf("the process of the container ended: %v: %s", werr, s.stderr)
	calls, procs := s.calls, s.procs
	s.calls, s.procs = nil, nil
	s.mu.Unlock()
	close(s.dead)
	s.dials.end()
	for _, ch := range calls {
		close(ch)
	}
	for _, p := range procs {
		p.finish(crashCode, s.err)
	}
}

func (s *Shim) handle(m message) {
	if m.Op == opDial {
		s.mu.Lock()
		f := s.onDial
		s.mu.Unlock()
		s.dials.accept(m, f)
		return
	}
	if m.ID&dialID != 0 {
		s.dials.handle(m)
		return
	}
	if m.Op == opSpans {
		if f := s.onSpans(); f != nil && m.Spans != nil {
			f(*m.Spans)
		}
		return
	}
	if m.Op == opKept {
		s.mu.Lock()
		f := s.onFile
		s.mu.Unlock()
		if f != nil && m.Kept != nil {
			f(*m.Kept)
		}
		return
	}
	if m.Op == opSeen {
		s.mu.Lock()
		f := s.sightings
		s.mu.Unlock()
		if f != nil {
			f(m.Seen)
		}
		return
	}
	if m.Op == opFlow {
		s.mu.Lock()
		f := s.bursts
		s.mu.Unlock()
		if f != nil {
			f(m.Flow)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.Op == opReply {
		if ch := s.calls[m.ID]; ch != nil {
			delete(s.calls, m.ID)
			ch <- m
		}
		return
	}
	p := s.procs[m.ID]
	if p == nil {
		return
	}
	switch m.Op {
	case opData:
		p.out.push(chunk{m.Stream, m.Data})
	case opAck:
		p.in.ack(m.Size)
	case opClose:
		p.in.stop()
	case opExit:
		delete(s.procs, m.ID)
		p.oom = m.OOM
		p.finish(m.Code, nil)
	}
}

// call sends a request and waits for its reply. p is the process that the
// request starts, if any.
func (s *Shim) call(m message, p *Process) (message, error) {
	ch := make(chan message, 1)
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return message{}, s.err
	}
	s.lastID++
	m.ID = s.lastID
	s.calls[m.ID] = ch
	if p != nil {
		p.s, p.id = s, m.ID
		p.in, p.out = newSender(s.conn, m.ID), newReceiver(s.conn, m.ID)
		s.procs[m.ID] = p
	}
	s.mu.Unlock()
	s.conn.send(m) // on errors the child is gone, which closes ch
	r, ok := <-ch
	var err error
	if !ok {
		err = s.err
	} else if r.Error != "" {
		err = errors.New(r.Error)
	}
	if err != nil && p != nil {
		s.mu.Lock()
		delete(s.procs, m.ID)
		s.mu.Unlock()
	}
	return r, err
}

// Start runs the container. After it ended, Start can run it again with the
// same file system (with Spec.MemFS: with the files of the image). With keep
// that also works in a new Shim.
//
// With restore the container continues from the checkpoint written for it.
func (s *Shim) Start(spec container.Spec, restore bool) (*Process, error) {
	return s.StartWith(spec, restore, nil)
}

// StartWith is Start; with restore and ck, the process reads the checkpoint
// through ck instead of opening it (see container.Checkpoint). The caller
// still closes ck.
func (s *Shim) StartWith(spec container.Spec, restore bool, ck *CheckpointFile) (*Process, error) {
	spec.Binds = s.files.share(spec.Binds)
	r := &startRequest{Root: s.root, Cache: image.CacheFor(s.root), ID: s.id, Spec: spec, Trace: spec.Trace != nil, Restore: restore, Keep: s.keep, Spans: s.onSpans() != nil}
	s.mu.Lock()
	r.ForwardTo = s.forwardTo
	s.mu.Unlock()
	if restore && ck != nil && ck.h != 0 {
		r.Checkpoint, _ = giveHandle(s.PID(), ck.h) // else it opens the file
	}
	if s.files.on() {
		var err error
		if r.Hypervisor, err = container.HypervisorToken(s.PID(), s.root, s.id, nil); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.ran = true
	s.mu.Unlock()
	return s.start(message{Op: opStart, Start: r}, spec.Stdin, spec.Stdout, spec.Stderr)
}

// Spent reports whether a new run should have a process of its own: this one
// is confined and has run the container. To make another VM it needs a token
// that reaches more than its own (lockdown.HypervisorToken), which must not
// get into the hands of a guest that took it over.
func (s *Shim) Spent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.files.on() && s.ran
}

// Exec starts an additional process in the running container.
func (s *Shim) Exec(e container.ExecSpec) (*Process, error) {
	return s.start(message{Op: opExec, Exec: &e}, e.Stdin, e.Stdout, e.Stderr)
}

func (s *Shim) start(m message, stdin io.Reader, stdout, stderr io.Writer) (*Process, error) {
	p := &Process{ended: make(chan struct{}), done: make(chan struct{})}
	m.Stdin = stdin != nil
	r, err := s.call(m, p)
	if err != nil {
		return nil, err
	}
	p.PID, p.PeerAddr = r.PID, r.Addr
	if stdin != nil {
		go p.sendInput(stdin)
	}
	go func() {
		defer close(p.done)
		for {
			c, ok := p.out.next()
			if !ok {
				break
			}
			w := stdout
			if c.stream == 2 {
				w = stderr
			}
			if _, err := w.Write(c.data); err != nil {
				p.out.discard()
				break
			}
			p.out.ack(len(c.data))
		}
		<-p.ended
	}()
	return p, nil
}

func (p *Process) sendInput(r io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if _, werr := p.in.write(0, buf[:n]); werr != nil {
			return
		}
		if err != nil {
			p.s.conn.send(message{Op: opEOF, ID: p.id})
			return
		}
	}
}

func (p *Process) finish(code int, err error) {
	p.code, p.err = code, err
	p.in.stop()
	p.out.finish()
	close(p.ended)
}

// Ended is closed when the process ended. Some of its output may still have to
// be written.
func (p *Process) Ended() <-chan struct{} { return p.ended }

// Done is closed when the process ended and its output is written.
func (p *Process) Done() <-chan struct{} { return p.done }

// Result returns the exit code of an ended process, and an error if it ended
// because the shim died.
func (p *Process) Result() (int, error) {
	<-p.ended
	return p.code, p.err
}

// OOMKilled reports whether memory ran out while the main process of a
// container ran: the kernel killed a process of it for that.
func (p *Process) OOMKilled() bool {
	<-p.ended
	return p.oom
}

// Resize changes the size of the process's terminal.
func (p *Process) Resize(rows, cols uint16) {
	p.s.conn.send(message{Op: opResize, ID: p.id, Rows: rows, Cols: cols})
}

// KillGroup ends a process started by Exec and the rest of its process group.
func (p *Process) KillGroup() { p.s.conn.send(message{Op: opKillGroup, ID: p.id}) }

// Signal sends a signal to the main process.
func (s *Shim) Signal(sig int) { s.conn.send(message{Op: opSignal, Signal: sig}) }

// Kill ends all processes of the container.
func (s *Shim) Kill() { s.conn.send(message{Op: opKill}) }

// Processes lists the processes in the container.
func (s *Shim) Processes() ([]kernel.ProcInfo, error) {
	r, err := s.call(message{Op: opTop}, nil)
	return r.Procs, err
}

// Checkpoint writes the state of the running container for a copy, container
// newID. The container pauses meanwhile. The result, which may be nil, goes
// to StartWith of the copy's Shim; it must be closed.
func (s *Shim) Checkpoint(newID string) (*CheckpointFile, error) {
	if s.files.on() {
		// The process writes the copy where the copy will be.
		if err := lockdown.GrantCopy(containerDir(s.root, s.id), containerDir(s.root, newID)); err != nil {
			return nil, err
		}
	}
	r, err := s.call(message{Op: opCheckpoint, NewID: newID}, nil)
	if err != nil || r.Handle == 0 {
		return nil, err
	}
	h, err := takeHandle(s.PID(), r.Handle)
	if err != nil {
		return nil, nil // the copy opens the file; the child's handle leaks
	}
	return &CheckpointFile{h}, nil
}

// CheckpointFile is the open file of a checkpoint, which the copy reads
// rather than opening it again (Windows; see container.Checkpoint).
type CheckpointFile struct{ h uintptr }

// Close may be called on nil.
func (f *CheckpointFile) Close() {
	if f != nil && f.h != 0 {
		closeHandle(f.h)
		f.h = 0
	}
}

// Pause stops all threads of the running container until Unpause.
func (s *Shim) Pause() error {
	_, err := s.call(message{Op: opPause}, nil)
	return err
}

// Unpause lets a paused container continue.
func (s *Shim) Unpause() error {
	_, err := s.call(message{Op: opUnpause}, nil)
	return err
}

// SetLimits changes the limits of the running container.
func (s *Shim) SetLimits(l kernel.Limits) { s.conn.send(message{Op: opLimits, Limits: &l}) }

// Ports returns the host addresses that the container listens on for its
// published ports, by container port, for TCP and UDP.
func (s *Shim) Ports() (tcp, udp map[uint16]string, err error) {
	r, err := s.call(message{Op: opPorts}, nil)
	return r.Ports, r.UDPPorts, err
}

// SetPeers replaces the other containers that the running container can reach.
func (s *Shim) SetPeers(peers []kernel.Peer) { s.conn.send(message{Op: opPeers, Peers: peers}) }

// Stats returns the resource use of the container.
func (s *Shim) Stats() (Stats, error) {
	r, err := s.call(message{Op: opStats}, nil)
	if err != nil || r.Stats == nil {
		return Stats{}, err
	}
	return *r.Stats, nil
}

// Terminate ends the process without its cooperation. The changes to the files
// of the container since the end of its last run are lost.
func (s *Shim) Terminate() {
	s.cmd.Process.Kill()
	<-s.dead
}

// Close removes the container and ends the process.
func (s *Shim) Close() {
	s.end(true)
	container.RemoveDirs(s.root, s.id) // the child may not (package lockdown)
}

// Leave ends the process. The files of the container stay if it was launched
// with keep.
func (s *Shim) Leave() { s.end(false) }

func (s *Shim) end(remove bool) {
	go func() { // a hanging child may not even read
		if remove {
			s.conn.send(message{Op: opRemove})
		}
		s.stdin.Close()
	}()
	select {
	case <-s.dead:
	case <-time.After(closeTimeout):
		s.Terminate()
	}
}
