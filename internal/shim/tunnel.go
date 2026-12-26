package shim

import (
	"net"
	"sync"

	"github.com/shibukawa/bacon/internal/duplex"
)

// What a container can connect to, see Shim.OnDial. Privileged ones also have
// the kinds of package nest.
const (
	DialDocker   = "docker"   // the Docker Engine API
	DialLocation = "location" // the host's location (container.ServeLocation)
	DialCamera   = "camera"   // the host's camera (container.ServeCamera)
	DialMic      = "mic"      // the host's microphone (container.ServeMic)
)

// dialID marks the IDs of connections: the child makes them, and they must
// differ from those of the requests, which the server makes.
const dialID = 1 << 63

// tunnels are connections from programs in the container to the server. They
// go through the messages between the two processes like the input and output
// of programs, and with the same flow control. Nothing listens anywhere, so
// nobody else can connect.
type tunnels struct {
	c *conn

	mu   sync.Mutex
	m    map[uint64]*tunnel
	last uint64
	over bool
}

type tunnel struct {
	in  *receiver
	out *sender
}

func (t *tunnels) add(id uint64) *tunnel {
	x := &tunnel{newReceiver(t.c, id), newSender(t.c, id)}
	if t.m == nil {
		t.m = map[uint64]*tunnel{}
	}
	t.m[id] = x
	return x
}

// dial connects c to the server, in the child. It returns when both
// directions have ended.
func (t *tunnels) dial(what string, c net.Conn) {
	t.mu.Lock()
	if t.over {
		t.mu.Unlock()
		c.Close()
		return
	}
	t.last++
	id := dialID | t.last
	x := t.add(id)
	t.mu.Unlock()
	t.c.send(message{Op: opDial, ID: id, Dial: what})
	t.run(id, x, c)
}

// accept handles opDial in the server.
func (t *tunnels) accept(m message, f func(string, *duplex.Conn)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.over || m.ID&dialID == 0 || t.m[m.ID] != nil {
		return
	}
	x := t.add(m.ID) // before the next message, which can have data for it
	a, b := duplex.Pipe("container")
	go t.run(m.ID, x, a)
	if f == nil {
		b.Close()
		return
	}
	go f(m.Dial, b)
}

// run copies between c and the other process.
func (t *tunnels) run(id uint64, x *tunnel, c net.Conn) {
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		buf := make([]byte, 32<<10)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				if _, werr := x.out.write(0, buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		t.c.send(message{Op: opEOF, ID: id})
	}()
	for {
		d, ok := x.in.next()
		if !ok {
			break
		}
		if _, err := c.Write(d.data); err != nil {
			x.in.discard()
			break
		}
		x.in.ack(len(d.data))
	}
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
		<-sent
	}
	c.Close()
	<-sent
	t.mu.Lock()
	delete(t.m, id)
	t.mu.Unlock()
}

// handle takes a message for a connection. It does not block.
func (t *tunnels) handle(m message) {
	t.mu.Lock()
	x := t.m[m.ID]
	t.mu.Unlock()
	if x == nil {
		return
	}
	switch m.Op {
	case opData:
		x.in.push(chunk{0, m.Data})
	case opEOF:
		x.in.finish()
	case opAck:
		x.out.ack(m.Size)
	case opClose:
		x.out.stop()
	}
}

// end closes all connections, as the other process is gone.
func (t *tunnels) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.over = true
	for _, x := range t.m {
		x.in.finish()
		x.out.stop()
	}
}
