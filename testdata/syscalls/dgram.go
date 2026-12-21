package main

import (
	"net"
	"time"

	"golang.org/x/sys/unix"
)

func init() { checks["dgramqueue"] = checkDgramQueue }

// checkDgramQueue sends datagrams to sockets that do not read them. A Unix
// socket makes its sender wait, or fail with EAGAIN, once the queue is full;
// UDP drops what does not fit. Neither keeps more than a bounded number.
func checkDgramQueue() {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	must(err)
	msg := make([]byte, 512)
	sent := 0
	for ; sent < 100000; sent++ {
		if err := unix.Send(fds[0], msg, unix.MSG_DONTWAIT); err != nil {
			check(err == unix.EAGAIN, "send to a full queue: %v", err)
			break
		}
	}
	check(sent > 0 && sent < 100000, "%d datagrams queued for a socket that does not read", sent)
	// A blocked sender goes on once one is read.
	done := make(chan error, 1)
	go func() { done <- unix.Send(fds[0], msg, 0) }()
	select {
	case err := <-done:
		check(false, "send to a full queue did not wait: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	buf := make([]byte, 1024)
	n, _, err := unix.Recvfrom(fds[1], buf, 0)
	check(err == nil && n == len(msg), "recv: %d %v", n, err)
	select {
	case err := <-done:
		check(err == nil, "waiting send: %v", err)
	case <-time.After(5 * time.Second):
		check(false, "send still waits after a datagram was read")
	}
	got := 0
	for {
		if _, _, err := unix.Recvfrom(fds[1], buf, unix.MSG_DONTWAIT); err != nil {
			break
		}
		got++
	}
	check(got == sent, "%d datagrams received of %d", got, sent)
	unix.Close(fds[0])
	unix.Close(fds[1])

	// UDP on the loopback.
	r, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	must(err)
	w, err := net.DialUDP("udp4", nil, r.LocalAddr().(*net.UDPAddr))
	must(err)
	for range 20000 {
		if _, err := w.Write(msg); err != nil {
			check(false, "udp send: %v", err)
			break
		}
	}
	got = 0
	r.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	for {
		if _, err := r.Read(buf); err != nil {
			break
		}
		got++
	}
	check(got > 0 && got < 20000, "%d of 20000 UDP datagrams kept for a socket that did not read", got)
	r.Close()
	w.Close()
}
