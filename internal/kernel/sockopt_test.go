//go:build !windows

package kernel

import (
	"encoding/binary"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// TestHostConnOpts checks that the host connection behind a guest TCP
// socket gets the guest's SO_KEEPALIVE, TCP_NODELAY and SO_LINGER, also
// when they are set before the connection exists.
func TestHostConnOpts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	host := func(c net.Conn, level, name int) int {
		rc, err := c.(*net.TCPConn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var v int
		rc.Control(func(fd uintptr) {
			v, err = unix.GetsockoptInt(int(fd), level, name)
		})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	i32 := func(v int) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(v)) }
	k := &Kernel{procs: map[int]*Process{}}
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := &socket{k: k, family: AF_INET, typ: SOCK_STREAM, opts: map[[2]int][]byte{}}
	s.rx = &streamBuf{q: &s.q}
	s.opts[[2]int{SOL_SOCKET, SO_KEEPALIVE}] = i32(1)
	s.mu.Lock()
	s.attachConn(c)
	s.mu.Unlock()
	if host(c, unix.SOL_SOCKET, unix.SO_KEEPALIVE) == 0 {
		t.Error("SO_KEEPALIVE set before connecting is not on the host connection")
	}
	if host(c, unix.IPPROTO_TCP, unix.TCP_NODELAY) == 0 {
		t.Error("the host connection uses Nagle's algorithm")
	}
	s.mu.Lock()
	delete(s.opts, [2]int{SOL_SOCKET, SO_KEEPALIVE})
	s.opts[[2]int{SOL_SOCKET, SO_LINGER}] = append(i32(1), i32(5)...)
	s.applyConnOpts(c)
	s.mu.Unlock()
	if host(c, unix.SOL_SOCKET, unix.SO_KEEPALIVE) != 0 {
		t.Error("keepalive is on without SO_KEEPALIVE")
	}
	rc, _ := c.(*net.TCPConn).SyscallConn()
	var l *unix.Linger
	rc.Control(func(fd uintptr) { l, err = unix.GetsockoptLinger(int(fd), unix.SOL_SOCKET, unix.SO_LINGER) })
	if err != nil || l.Onoff == 0 {
		t.Errorf("SO_LINGER of the host connection: %+v, %v", l, err)
	}
}
