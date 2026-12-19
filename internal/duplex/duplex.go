// Package duplex makes connections within this process. Unlike those of
// net.Pipe they have a buffer, and each side can end its output with
// CloseWrite and still read, which the Docker Engine API needs: docker exec -i
// ends the input of a program that still writes its output.
package duplex

import (
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// bufSize is how much one side can write before the other reads.
const bufSize = 256 << 10

// Conn is one end of a connection.
type Conn struct {
	in, out *half
	addr    net.Addr
}

// half carries the data of one direction.
type half struct {
	mu     sync.Mutex
	wake   sync.Cond
	buf    []byte
	eof    bool // the writer has finished
	closed bool // the reader is gone
	rd, wd deadline
}

// deadline makes the waiting side of a half wake up.
type deadline struct {
	t     time.Time
	timer *time.Timer
}

func (d *deadline) passed() bool { return !d.t.IsZero() && !time.Now().Before(d.t) }

func (h *half) setDeadline(d *deadline, t time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	if d.t = t; !t.IsZero() {
		if wait := time.Until(t); wait > 0 {
			d.timer = time.AfterFunc(wait, func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.wake.Broadcast()
			})
		}
	}
	h.wake.Broadcast()
}

type addr string

func (a addr) Network() string { return "unix" }
func (a addr) String() string  { return string(a) }

// Pipe returns both ends of a new connection. name is its address.
func Pipe(name string) (*Conn, *Conn) {
	a, b := &half{}, &half{}
	a.wake.L, b.wake.L = &a.mu, &b.mu
	return &Conn{a, b, addr(name)}, &Conn{b, a, addr(name)}
}

func (c *Conn) Read(p []byte) (int, error) {
	h := c.in
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		switch {
		case h.closed:
			return 0, net.ErrClosed
		case h.rd.passed():
			return 0, os.ErrDeadlineExceeded
		case len(p) == 0:
			return 0, nil
		case len(h.buf) > 0:
			n := copy(p, h.buf)
			if h.buf = h.buf[n:]; len(h.buf) == 0 {
				h.buf = nil
			}
			h.wake.Broadcast()
			return n, nil
		case h.eof:
			return 0, io.EOF
		}
		h.wake.Wait()
	}
}

func (c *Conn) Write(p []byte) (int, error) {
	h := c.out
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for {
		switch {
		case h.eof:
			return n, net.ErrClosed
		case h.closed:
			return n, io.ErrClosedPipe
		case h.wd.passed():
			return n, os.ErrDeadlineExceeded
		case n == len(p):
			return n, nil
		}
		if k := min(bufSize-len(h.buf), len(p)-n); k > 0 {
			h.buf = append(h.buf, p[n:n+k]...)
			n += k
			h.wake.Broadcast()
			continue
		}
		h.wake.Wait()
	}
}

// CloseWrite ends what the other side reads, after what was written.
func (c *Conn) CloseWrite() error {
	c.out.mu.Lock()
	defer c.out.mu.Unlock()
	c.out.eof = true
	c.out.wake.Broadcast()
	return nil
}

// Close ends both directions. The other side can read what was written.
func (c *Conn) Close() error {
	c.CloseWrite()
	c.in.mu.Lock()
	defer c.in.mu.Unlock()
	c.in.closed, c.in.buf = true, nil
	c.in.wake.Broadcast()
	return nil
}

func (c *Conn) LocalAddr() net.Addr  { return c.addr }
func (c *Conn) RemoteAddr() net.Addr { return c.addr }

func (c *Conn) SetDeadline(t time.Time) error {
	c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

func (c *Conn) SetReadDeadline(t time.Time) error {
	c.in.setDeadline(&c.in.rd, t)
	return nil
}

func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.out.setDeadline(&c.out.wd, t)
	return nil
}
