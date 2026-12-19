package shim

import (
	"bufio"
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/duplex"
)

// link connects two ends of the protocol, as the two processes are.
func link(t *testing.T, onDial func(string, *duplex.Conn)) (child, server *tunnels) {
	child, server = &tunnels{}, &tunnels{}
	loop := func(from *tunnels, handle func(message)) {
		r, w := io.Pipe()
		t.Cleanup(func() { w.Close() })
		from.c = &conn{w: w}
		go func() {
			br := bufio.NewReader(r)
			for {
				m, err := receive(br)
				if err != nil {
					return
				}
				handle(m)
			}
		}()
	}
	loop(child, func(m message) {
		if m.Op == opDial {
			server.accept(m, onDial)
		} else {
			server.handle(m)
		}
	})
	loop(server, child.handle)
	return child, server
}

func (t *tunnels) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m)
}

func TestTunnel(t *testing.T) {
	child, server := link(t, func(what string, c *duplex.Conn) {
		b, _ := io.ReadAll(c) // until the program ends its side
		c.Write([]byte(what + ":"))
		c.Write(b)
		c.Close()
	})
	in := bytes.Repeat([]byte("x"), 3*window) // needs acknowledgements
	guest, host := duplex.Pipe("t")
	go child.dial("docker", host)
	go func() {
		guest.Write(in)
		guest.CloseWrite()
	}()
	guest.SetDeadline(time.Now().Add(10 * time.Second))
	out, err := io.ReadAll(guest)
	if err != nil || !bytes.Equal(out, append([]byte("docker:"), in...)) {
		t.Fatalf("%d bytes, %v", len(out), err)
	}
	guest.Close()
	for end := time.Now().Add(5 * time.Second); child.count()+server.count() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("connections are left:", child.count(), server.count())
		}
	}
}

// The end of the process of a container ends its connections, and so does a
// server that answers nothing.
func TestTunnelEnds(t *testing.T) {
	conns := make(chan *duplex.Conn, 1)
	child, server := link(t, func(_ string, c *duplex.Conn) { conns <- c })
	_, host := duplex.Pipe("t")
	go child.dial("docker", host)
	c := <-conns
	server.end()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Error("after the end:", err)
	}
	if _, err := c.Write([]byte("x")); err == nil {
		c.Write([]byte("x"))
	}

	child, _ = link(t, nil)
	guest, host := duplex.Pipe("t")
	go child.dial("docker", host)
	guest.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := guest.Read(make([]byte, 1)); err != io.EOF {
		t.Error("with nobody there:", err)
	}
}
