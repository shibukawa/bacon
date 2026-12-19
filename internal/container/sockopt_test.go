package container

import (
	"context"
	"io"
	"net"
	"strconv"
	"syscall"
	"testing"
)

// TestSockopt runs testdata/sockopt: SO_RCVTIMEO and SO_SNDTIMEO end
// blocking calls, SO_LINGER of 0 resets, multicast memberships deliver,
// SOCK_SEQPACKET keeps records and recvmmsg receives several datagrams.
func TestSockopt(t *testing.T) {
	runGuestGo(t, "sockopt")
}

// TestLinger runs testdata/linger against a server here that reads the
// second of three connections only: close with SO_LINGER waits for the
// data that is still to go to the host.
func TestLinger(t *testing.T) {
	// A small receive buffer of its own, which accepted connections take:
	// the host grows buffers that are not set (macOS up to several MB), and
	// a connection that is not read could then take all the data, so that
	// nothing waits to go out and close rightly returns at once.
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) { serr = setRcvBuf(fd, 64<<10) }); err != nil {
			return err
		}
		return serr
	}}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan int64, 1)
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				c.Close()
			}
		}()
		for i := 0; ; i++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if i != 1 {
				held = append(held, c) // never read
				continue
			}
			go func() {
				n, _ := io.Copy(io.Discard, c)
				c.Close()
				got <- n
			}()
		}
	}()
	runGuestGoWith(t, "linger", func(s *Spec) {
		s.Env = []string{"PORT=" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}
	})
	if n := <-got; n != 1<<20 {
		t.Errorf("the server got %d bytes of the second connection, want %d", n, 1<<20)
	}
}

// TestMessageQueues runs testdata/ipcmsg: System V and POSIX message queues.
func TestMessageQueues(t *testing.T) {
	runGuestGo(t, "ipcmsg")
}
