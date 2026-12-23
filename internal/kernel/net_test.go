package kernel

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

// TestCloseSendsRest closes connections that still have data to send. Servers
// do that after the last answer.
func TestCloseSendsRest(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	k := &Kernel{procs: map[int]*Process{}}
	th := &Thread{P: &Process{k: k, FDs: NewFDTable()}}
	data := bytes.Repeat([]byte("answer "), 10000)
	for _, how := range []int{-1, SHUT_WR, SHUT_RDWR} {
		for range 50 {
			host, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			c, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			s := &socket{k: k, family: AF_INET, typ: SOCK_STREAM, opts: map[[2]int][]byte{}}
			s.rx = &streamBuf{q: &s.q}
			s.attachConn(c)
			fd := int(th.installSocket(s, 0))
			s.mu.Lock()
			for b := data; len(b) > 0; b = b[7000:] {
				s.txLen += 7000
				s.tx <- b[:7000]
			}
			s.mu.Unlock()
			if how >= 0 {
				if r := th.sysShutdown(fd, how); r != 0 {
					t.Fatalf("shutdown: %d", int64(r))
				}
			}
			th.P.FDs.Close(fd)
			host.SetDeadline(time.Now().Add(10 * time.Second))
			got, err := io.ReadAll(host)
			host.Close()
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("after shutdown %d: %d of %d bytes, %v", how, len(got), len(data), err)
			}
		}
	}
}

// TestUnixPeerClosedHangsUp closes one end of Unix socket pairs: the other
// polls POLLHUP besides POLLIN, as Linux shuts it in both directions. lmkd
// closes the socket of a client that went only on POLLHUP, and reads EOF
// for ever otherwise.
func TestUnixPeerClosedHangsUp(t *testing.T) {
	k := &Kernel{procs: map[int]*Process{}}
	th := &Thread{P: &Process{k: k, FDs: NewFDTable()}}
	for _, typ := range []int{SOCK_STREAM, SOCK_SEQPACKET} {
		a, b := th.newSocket(AF_UNIX, typ, 0), th.newSocket(AF_UNIX, typ, 0)
		a.peer, b.peer = b, a
		a.state, b.state = ssConnected, ssConnected
		if r := a.Readiness(POLLIN | POLLOUT); r != POLLOUT {
			t.Fatalf("type %d, open: %#x", typ, r)
		}
		fd := int(th.installSocket(b, 0))
		th.FDs().Close(fd)
		if r := a.Readiness(POLLIN); r&(POLLIN|POLLHUP) != POLLIN|POLLHUP {
			t.Errorf("type %d, peer closed: %#x, want POLLIN|POLLHUP", typ, r)
		}
	}
}
