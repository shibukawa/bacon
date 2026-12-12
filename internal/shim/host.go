//go:build windows

package shim

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/shibukawa/tct/internal/container"
	"github.com/shibukawa/tct/internal/kernel"
)

// Container is a container running in a shim process.
type Container struct {
	cmd *exec.Cmd
	f   *framer
	PID int // of the shim process

	mu         sync.Mutex
	nextCall   uint64
	pending    map[uint64]chan reply
	outs       map[uint32]io.Writer // channel -> output
	exits      map[uint32]chan int  // stream -> exit code (buffered)
	nextStream uint32
	gone       bool
	dead       chan struct{} // closed when the shim's output ends
	closeOnce  sync.Once
}

// Start runs a shim (exe shim) and starts the container in it. stdin, if
// not nil, feeds the main process; output goes to stdout and stderr.
func Start(exe string, a StartArgs, stdin io.Reader, stdout, stderr io.Writer) (*Container, error) {
	if a.Spec.Prepare != nil {
		return nil, errors.New("shim: Spec.Prepare cannot run in another process")
	}
	cmd := exec.Command(exe, "shim")
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &Container{
		cmd: cmd, f: &framer{w: in}, PID: cmd.Process.Pid,
		pending: map[uint64]chan reply{}, outs: map[uint32]io.Writer{},
		exits: map[uint32]chan int{0: make(chan int, 1)}, nextStream: 1,
		dead: make(chan struct{}),
	}
	c.outs[channel(0, 1)] = stdout
	c.outs[channel(0, 2)] = stderr
	go c.read(out)
	a.Spec.Stdin, a.Spec.Stdout, a.Spec.Stderr, a.Spec.Trace = nil, nil, nil, nil
	if _, err := c.call("start", a); err != nil {
		c.Close()
		return nil, err
	}
	if stdin != nil && a.OpenStdin {
		go c.copyIn(0, stdin)
	}
	return c, nil
}

func (c *Container) read(r io.Reader) {
	defer func() {
		c.mu.Lock()
		c.gone = true
		for id, ch := range c.pending {
			ch <- reply{ID: id, Error: errClosed.Error()}
			delete(c.pending, id)
		}
		// Processes whose exit was not reported died with the shim.
		for _, ch := range c.exits {
			select {
			case ch <- 128 + 9:
			default:
			}
		}
		c.mu.Unlock()
		close(c.dead)
	}()
	for {
		typ, ch, payload, err := readFrame(r)
		if err != nil {
			return
		}
		switch typ {
		case fReply:
			var rp reply
			if json.Unmarshal(payload, &rp) != nil {
				continue
			}
			c.mu.Lock()
			w := c.pending[rp.ID]
			delete(c.pending, rp.ID)
			c.mu.Unlock()
			if w != nil {
				w <- rp
			}
		case fData:
			c.mu.Lock()
			w := c.outs[ch]
			c.mu.Unlock()
			if w != nil {
				w.Write(payload)
			}
		case fExit:
			code, _ := strconv.Atoi(string(payload))
			c.mu.Lock()
			e := c.exits[ch>>2]
			c.mu.Unlock()
			if e != nil {
				select {
				case e <- code:
				default:
				}
			}
		}
	}
}

func (c *Container) copyIn(stream uint32, r io.Reader) {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if c.f.send(fData, channel(stream, 0), buf[:n]) != nil {
				return
			}
		}
		if err != nil {
			c.f.send(fEOF, channel(stream, 0), nil)
			return
		}
	}
}

func (c *Container) call(op string, args any) (json.RawMessage, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	w := make(chan reply, 1)
	c.mu.Lock()
	if c.gone {
		c.mu.Unlock()
		return nil, errClosed
	}
	c.nextCall++
	id := c.nextCall
	c.pending[id] = w
	c.mu.Unlock()
	if err := c.f.sendJSON(fCall, 0, call{ID: id, Op: op, Args: b}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}
	rp := <-w
	if rp.Error != "" {
		return nil, errors.New(rp.Error)
	}
	return rp.Result, nil
}

// Wait returns the main process's exit status.
func (c *Container) Wait() int {
	code := <-c.exits[0]
	c.exits[0] <- code // for later callers
	return code
}

// Signal sends sig to process pid in the container (kernel.Kernel.Signal).
func (c *Container) Signal(pid, sig int) { c.call("signal", signalArgs{pid, sig}) }

// Kill kills every process; the shim then exits.
func (c *Container) Kill() {
	if _, err := c.call("kill", nil); err != nil {
		c.terminate()
	}
}

// Resize changes the terminal size of a stream.
func (c *Container) Resize(stream uint32, rows, cols uint16) {
	c.call("resize", resizeArgs{stream, rows, cols})
}

// Processes lists the container's processes.
func (c *Container) Processes() ([]kernel.ProcInfo, error) {
	b, err := c.call("ps", nil)
	if err != nil {
		return nil, err
	}
	var ps []kernel.ProcInfo
	return ps, json.Unmarshal(b, &ps)
}

// Checkpoint writes the container's state for a copy, container newID (see
// StartArgs.Restore). The container pauses meanwhile.
func (c *Container) Checkpoint(newID string) error {
	_, err := c.call("checkpoint", CheckpointArgs{NewID: newID})
	return err
}

// Ports returns the host addresses the container listens on for its
// published ports, by container port.
func (c *Container) Ports() (map[uint16]string, error) {
	b, err := c.call("ports", nil)
	if err != nil {
		return nil, err
	}
	var m map[uint16]string
	return m, json.Unmarshal(b, &m)
}

// Mem returns guest memory use.
func (c *Container) Mem() (MemInfo, error) {
	var m MemInfo
	b, err := c.call("mem", nil)
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// Exec is a process started with Container.Exec.
type Exec struct {
	c      *Container
	Stream uint32
	PID    int
	exit   chan int
}

// Wait returns the process's exit status.
func (e *Exec) Wait() int { return <-e.exit }

// Resize changes its terminal size.
func (e *Exec) Resize(rows, cols uint16) { e.c.Resize(e.Stream, rows, cols) }

// Exec starts a process in the container (docker exec).
func (c *Container) Exec(spec container.ExecSpec, stdin io.Reader, stdout, stderr io.Writer) (*Exec, error) {
	c.mu.Lock()
	stream := c.nextStream
	c.nextStream++
	e := &Exec{c: c, Stream: stream, exit: make(chan int, 1)}
	c.exits[stream] = e.exit
	c.outs[channel(stream, 1)] = stdout
	c.outs[channel(stream, 2)] = stderr
	c.mu.Unlock()
	spec.Stdin, spec.Stdout, spec.Stderr = nil, nil, nil
	b, err := c.call("exec", ExecArgs{Stream: stream, Spec: spec, AttachStdin: stdin != nil})
	if err != nil {
		c.mu.Lock()
		delete(c.exits, stream)
		c.mu.Unlock()
		return nil, err
	}
	json.Unmarshal(b, &e.PID)
	if stdin != nil {
		go c.copyIn(stream, stdin)
	}
	return e, nil
}

func (c *Container) terminate() {
	if c.cmd.Process != nil {
		c.cmd.Process.Kill()
	}
}

// Close stops the container if it still runs and waits for the shim.
func (c *Container) Close() { c.closeOnce.Do(c.close) }

func (c *Container) close() {
	select {
	case <-c.dead:
	default:
		c.Kill()
		select {
		case <-c.dead:
		case <-time.After(10 * time.Second):
			c.terminate()
			<-c.dead
		}
	}
	c.cmd.Wait()
}

// String identifies the shim.
func (c *Container) String() string { return fmt.Sprintf("shim pid %d", c.PID) }
