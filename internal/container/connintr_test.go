package container

import (
	"net"
	"strconv"
	"testing"
)

// TestConnectInterrupted runs testdata/connintr against a server here:
// connect goes on after a signal handler (Go's runtime sends its threads
// SIGURG at any time).
func TestConnectInterrupted(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	runGuestGoWith(t, "connintr", func(s *Spec) {
		s.Env = []string{"PORT=" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}
	})
}
