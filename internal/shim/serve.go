//go:build windows

package shim

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/shibukawa/tct/internal/container"
	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/kernel"
)

// StartArgs creates and starts the container (call "start").
type StartArgs struct {
	StoreRoot string
	ID        string
	Spec      container.Spec // without its streams and Trace
	Trace     bool           // trace system calls to the shim's stderr
	OpenStdin bool           // stream 0 has standard input
	// Restore runs the container from the checkpoint written for ID
	// (container.Checkpoint) instead of starting it afresh.
	Restore bool
}

// CheckpointArgs writes a checkpoint for a copy (call "checkpoint").
type CheckpointArgs struct{ NewID string }

// ExecArgs starts a process in the container (call "exec").
type ExecArgs struct {
	Stream      uint32
	Spec        container.ExecSpec // without its streams
	AttachStdin bool
}

type signalArgs struct{ PID, Sig int }

type resizeArgs struct {
	Stream     uint32
	Rows, Cols uint16
}

// MemInfo is the container's guest memory use.
type MemInfo struct{ Used, Limit uint64 }

// server is the shim end.
type server struct {
	f *framer

	mu     sync.Mutex
	store  *image.Store
	c      *container.Container
	stdins map[uint32]*bufPipe
	ttys   map[uint32]*kernel.TTY
	done   chan int // the container's exit code, once
}

// Serve runs the shim protocol on in/out until the container has stopped
// (or the daemon is gone) and returns the exit status for the process.
func Serve(in io.Reader, out io.Writer) int {
	s := &server{f: &framer{w: out}, stdins: map[uint32]*bufPipe{}, ttys: map[uint32]*kernel.TTY{}, done: make(chan int, 1)}
	go func() {
		for {
			typ, ch, payload, err := readFrame(in)
			if err != nil {
				// The daemon went away: stop the container.
				s.shutdown()
				s.done <- 137
				return
			}
			switch typ {
			case fCall:
				var c call
				if json.Unmarshal(payload, &c) == nil {
					go s.handle(c)
				}
			case fData:
				if p := s.stdin(ch >> 2); p != nil {
					p.Write(payload)
				}
			case fEOF:
				if p := s.stdin(ch >> 2); p != nil {
					p.Close()
				}
			}
		}
	}()
	return <-s.done
}

func (s *server) stdin(stream uint32) *bufPipe {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdins[stream]
}

func (s *server) shutdown() {
	s.mu.Lock()
	c := s.c
	s.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

func (s *server) handle(c call) {
	res, err := s.dispatch(c)
	r := reply{ID: c.ID}
	if err != nil {
		r.Error = err.Error()
	} else if res != nil {
		r.Result, _ = json.Marshal(res)
	}
	s.f.sendJSON(fReply, 0, r)
}

func (s *server) container() (*container.Container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		return nil, fmt.Errorf("container is not running")
	}
	return s.c, nil
}

func (s *server) dispatch(c call) (any, error) {
	switch c.Op {
	case "start":
		var a StartArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return nil, err
		}
		return nil, s.start(a)
	case "checkpoint":
		var a CheckpointArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return nil, err
		}
		cc, err := s.container()
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		store := s.store
		s.mu.Unlock()
		return nil, cc.Checkpoint(store, a.NewID)
	case "ports":
		cc, err := s.container()
		if err != nil {
			return nil, err
		}
		return cc.K.NetConfig().PublishedAddrs(), nil
	case "exec":
		var a ExecArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return nil, err
		}
		return s.exec(a)
	case "signal":
		var a signalArgs
		json.Unmarshal(c.Args, &a)
		cc, err := s.container()
		if err != nil {
			return nil, err
		}
		cc.K.Signal(a.PID, a.Sig)
		return nil, nil
	case "kill":
		cc, err := s.container()
		if err != nil {
			return nil, err
		}
		cc.K.Kill()
		return nil, nil
	case "resize":
		var a resizeArgs
		json.Unmarshal(c.Args, &a)
		s.mu.Lock()
		tty := s.ttys[a.Stream]
		s.mu.Unlock()
		if tty != nil {
			tty.Resize(a.Rows, a.Cols)
		}
		return nil, nil
	case "ps":
		cc, err := s.container()
		if err != nil {
			return nil, err
		}
		return cc.K.Processes(), nil
	case "mem":
		cc, err := s.container()
		if err != nil {
			return nil, err
		}
		return MemInfo{Used: uint64(cc.M.Mem.Used()) * 4096, Limit: cc.M.Mem.Size}, nil
	}
	return nil, fmt.Errorf("shim: unknown call %q", c.Op)
}

func (s *server) start(a StartArgs) error {
	store, err := image.Open(a.StoreRoot)
	if err != nil {
		return err
	}
	spec := a.Spec
	if a.Trace {
		spec.Trace = os.Stderr
	}
	if a.OpenStdin {
		p := newBufPipe()
		s.mu.Lock()
		s.stdins[0] = p
		s.mu.Unlock()
		spec.Stdin = p
	}
	spec.Stdout = streamWriter{s.f, channel(0, 1)}
	spec.Stderr = streamWriter{s.f, channel(0, 2)}
	if spec.TTY {
		spec.Stderr = spec.Stdout
	}
	var cc *container.Container
	if a.Restore {
		if cc, err = container.Restore(store, a.ID, spec); err != nil {
			return err
		}
	} else {
		if cc, err = container.Create(store, a.ID, spec); err != nil {
			return err
		}
		if err := cc.Start(); err != nil {
			cc.Close()
			return err
		}
	}
	s.mu.Lock()
	s.store = store
	s.c = cc
	if cc.TTY != nil {
		s.ttys[0] = cc.TTY
	}
	s.mu.Unlock()
	go func() {
		code := cc.Wait()
		// Release the container's files before the daemon hears of the
		// exit: it may delete the container right away.
		cc.Close()
		s.f.send(fExit, channel(0, 0), []byte(fmt.Sprint(code)))
		s.done <- code
	}()
	return nil
}

func (s *server) exec(a ExecArgs) (any, error) {
	cc, err := s.container()
	if err != nil {
		return nil, err
	}
	e := a.Spec
	if a.AttachStdin {
		p := newBufPipe()
		s.mu.Lock()
		s.stdins[a.Stream] = p
		s.mu.Unlock()
		e.Stdin = p
	}
	e.Stdout = streamWriter{s.f, channel(a.Stream, 1)}
	e.Stderr = streamWriter{s.f, channel(a.Stream, 2)}
	if e.TTY {
		e.Stderr = e.Stdout
	}
	p, tty, err := cc.Exec(e)
	if err != nil {
		return nil, err
	}
	if tty != nil {
		s.mu.Lock()
		s.ttys[a.Stream] = tty
		s.mu.Unlock()
	}
	go func() {
		<-p.Done
		s.mu.Lock()
		delete(s.ttys, a.Stream)
		delete(s.stdins, a.Stream)
		s.mu.Unlock()
		s.f.send(fExit, channel(a.Stream, 0), []byte(fmt.Sprint(p.ExitCode())))
	}()
	return p.PID, nil
}

// bufPipe is a pipe whose writer never blocks, so that a process not
// reading its input cannot stall the connection.
type bufPipe struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	closed bool
}

func newBufPipe() *bufPipe {
	p := &bufPipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *bufPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	p.buf = append(p.buf, b...)
	p.cond.Broadcast()
	return len(b), nil
}

func (p *bufPipe) Close() error {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	return nil
}

func (p *bufPipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 && !p.closed {
		p.cond.Wait()
	}
	if len(p.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(b, p.buf)
	p.buf = p.buf[n:]
	return n, nil
}
