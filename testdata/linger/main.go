// Command linger checks close of TCP connections with SO_LINGER on, to a
// server of the host at host.docker.internal:PORT that reads its first and
// third connection never and its second one to the end. close waits for
// the data until the linger time is up, returns as soon as it is through,
// and does not wait on a non-blocking socket. It prints "ok" or what went
// wrong.
package main

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func check(what string, err error) {
	if err != nil {
		fail("%s: %v", what, err)
	}
}

var server unix.SockaddrInet4

func dial(secs int32) int {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	check("socket", err)
	check("connect", unix.Connect(fd, &server))
	check("SO_LINGER", unix.SetsockoptLinger(fd, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1, Linger: secs}))
	return fd
}

// fill writes until nothing more fits and data waits to go out (SIOCOUTQ).
// A write that would block alone does not say so: the host grows its send
// buffer (Linux up to several MB) while the guest waits, and a connection
// taken for full may still take all that was written.
func fill(fd int) {
	check("nonblock", unix.SetNonblock(fd, true))
	b := make([]byte, 64<<10)
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		if _, err := unix.Write(fd, b); err == unix.EAGAIN {
			time.Sleep(100 * time.Millisecond) // let the host's buffers fill
			if _, err := unix.Write(fd, b); err == unix.EAGAIN {
				n, err := unix.IoctlGetInt(fd, unix.SIOCOUTQ)
				check("SIOCOUTQ", err)
				if n > 0 {
					return
				}
			}
		} else {
			check("write", err)
		}
	}
	fail("the connection never filled")
}

func closeTook(fd int) time.Duration {
	start := time.Now()
	check("close", unix.Close(fd))
	return time.Since(start)
}

func main() {
	port, _ := strconv.Atoi(os.Getenv("PORT"))
	server = unix.SockaddrInet4{Addr: netip.MustParseAddr("10.89.255.254").As4(), Port: port}

	// 1: not read; close waits for the linger time.
	a := dial(1)
	fill(a)
	check("blocking", unix.SetNonblock(a, false))
	if d := closeTook(a); d < 800*time.Millisecond || d > 5*time.Second {
		fail("close of an unread connection with SO_LINGER 1 took %v", d)
	}

	// 2: read; close returns once the data is through.
	b := dial(20)
	data := make([]byte, 1<<20)
	for off := 0; off < len(data); {
		n, err := unix.Write(b, data[off:])
		check("write", err)
		off += n
	}
	if d := closeTook(b); d > 10*time.Second {
		fail("close of a connection that is read took %v", d)
	}

	// 3: not read, non-blocking: close does not wait.
	c := dial(20)
	fill(c)
	if d := closeTook(c); d > time.Second {
		fail("close of a non-blocking socket took %v", d)
	}
	fmt.Println("ok")
}
