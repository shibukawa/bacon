// Command ckqueues makes kernel state that a checkpoint must keep (message
// queues with messages, SOCK_SEQPACKET records, a multicast membership, the
// cgroup's CPU limit), prints "ready", waits and then checks it: run in the
// copy, it prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func check(what string, e error) {
	if e != nil && e != unix.Errno(0) {
		fail("%s: %v", what, e)
	}
}

type mqAttr struct {
	flags, maxmsg, msgsize, curmsgs int64
	_                               [4]int64
}

func main() {
	// System V
	id, _, e := unix.Syscall(unix.SYS_MSGGET, 0x5150, 0o1000|0o600, 0)
	check("msgget", e)
	msg := make([]byte, 8+4)
	*(*int64)(unsafe.Pointer(&msg[0])) = 4
	copy(msg[8:], "sysv")
	_, _, e = unix.Syscall6(unix.SYS_MSGSND, id, uintptr(unsafe.Pointer(&msg[0])), 4, 0, 0, 0)
	check("msgsnd", e)

	// POSIX
	name, _ := unix.BytePtrFromString("ck")
	mq, _, e := unix.Syscall6(unix.SYS_MQ_OPEN, uintptr(unsafe.Pointer(name)), unix.O_CREAT|unix.O_RDWR, 0o600, uintptr(unsafe.Pointer(&mqAttr{maxmsg: 4, msgsize: 64})), 0, 0)
	check("mq_open", e)
	text := []byte("posix")
	_, _, e = unix.Syscall6(unix.SYS_MQ_TIMEDSEND, mq, uintptr(unsafe.Pointer(&text[0])), 5, 3, 0, 0)
	check("mq_send", e)

	// SOCK_SEQPACKET
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET, 0)
	check("socketpair", err)
	unix.Write(sv[0], []byte("rec1"))
	unix.Write(sv[0], []byte("rec2"))

	// multicast
	r, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	check("socket", err)
	check("bind", unix.Bind(r, &unix.SockaddrInet4{}))
	group := [4]byte{239, 9, 9, 9}
	check("IP_ADD_MEMBERSHIP", unix.SetsockoptIPMreq(r, unix.IPPROTO_IP, unix.IP_ADD_MEMBERSHIP, &unix.IPMreq{Multiaddr: group}))
	tv := unix.NsecToTimeval(int64(2 * time.Second))
	check("SO_RCVTIMEO", unix.SetsockoptTimeval(r, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv))

	fmt.Println("ready")
	time.Sleep(1500 * time.Millisecond)

	buf := make([]byte, 64)
	got := make([]byte, 8+64)
	n, _, e := unix.Syscall6(unix.SYS_MSGRCV, id, uintptr(unsafe.Pointer(&got[0])), 64, 0, 0o4000, 0)
	if e != 0 || string(got[8:8+n]) != "sysv" || *(*int64)(unsafe.Pointer(&got[0])) != 4 {
		fail("msgrcv: %q, %v", got[8:8+n], e)
	}
	var prio uint32
	n, _, e = unix.Syscall6(unix.SYS_MQ_TIMEDRECEIVE, mq, uintptr(unsafe.Pointer(&buf[0])), 64, uintptr(unsafe.Pointer(&prio)), 0, 0)
	if e != 0 || string(buf[:n]) != "posix" || prio != 3 {
		fail("mq_receive: %q prio %d, %v", buf[:n], prio, e)
	}
	if _, err := os.Stat("/dev/mqueue/ck"); err != nil {
		fail("%v", err)
	}
	for _, want := range []string{"rec1", "rec2"} {
		n, err := unix.Read(sv[1], buf)
		if err != nil || string(buf[:n]) != want {
			fail("record: %q, %v; want %q", buf[:n], err, want)
		}
	}
	sa, err := unix.Getsockname(r)
	check("getsockname", err)
	s, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	check("socket", err)
	check("sendto", unix.Sendto(s, []byte("group"), 0, &unix.SockaddrInet4{Addr: group, Port: sa.(*unix.SockaddrInet4).Port}))
	var k int
	for {
		k, _, err = unix.Recvfrom(r, buf, 0)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil || string(buf[:k]) != "group" {
		fail("multicast after the checkpoint: %q, %v", buf[:max(k, 0)], err)
	}
	b, _ := os.ReadFile("/sys/fs/cgroup/cpu.max")
	if strings.TrimSpace(string(b)) != "200000 100000" {
		fail("cpu.max: %q", b)
	}
	fmt.Println("ok")
}
