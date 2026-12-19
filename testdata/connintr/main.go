// Command connintr connects to host.docker.internal:PORT again and again
// while another thread sends signals to the connecting one. With SA_RESTART
// (Go's handlers) and no SO_SNDTIMEO, connect goes on after the handler: it
// neither fails with EINTR nor with EALREADY or EISCONN. It prints "ok" or
// what went wrong.
package main

import (
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

func main() {
	port, _ := strconv.Atoi(os.Getenv("PORT"))
	server := unix.SockaddrInet4{Addr: netip.MustParseAddr("10.89.255.254").As4(), Port: port}
	got := make(chan os.Signal, 1)
	signal.Notify(got, unix.SIGUSR1)
	runtime.LockOSThread()
	pid, tid := unix.Getpid(), unix.Gettid()
	var stop atomic.Bool
	go func() {
		for !stop.Load() {
			unix.Tgkill(pid, tid, unix.SIGUSR1)
			time.Sleep(50 * time.Microsecond)
		}
	}()
	for i := range 200 {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err != nil {
			fail("socket: %v", err)
		}
		if err := unix.Connect(fd, &server); err != nil {
			fail("connect %d: %v", i, err)
		}
		if err := unix.Connect(fd, &server); err != unix.EISCONN {
			fail("connect %d again: %v, want EISCONN", i, err)
		}
		unix.Close(fd)
	}
	stop.Store(true)
	select {
	case <-got:
	default:
		fail("no signal came")
	}
	fmt.Println("ok")
}

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}
