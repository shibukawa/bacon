package main

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() { checks["sizes"] = checkSizes }

// checkSizes passes system calls lengths far beyond the memory behind them:
// one page, followed by an unmapped one. Each call must fail or be cut short
// as in Linux; the kernel must not take the length as the size of a buffer
// of its own.
func checkSizes() {
	m, err := unix.Mmap(-1, 0, 2*4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	must(err)
	page := uintptr(unsafe.Pointer(&m[0]))
	// Raw: unix.Munmap would look the mapping up and unmap all of it.
	if _, _, e := unix.Syscall(unix.SYS_MUNMAP, page+4096, 4096, 0); e != 0 {
		panic(e)
	}
	buf := m[:4096]
	const huge = 1 << 40

	// getdents64: count, an unsigned int, is the room in the buffer, not
	// what is filled.
	d, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	must(err)
	n, _, e := unix.Syscall(unix.SYS_GETDENTS64, uintptr(d), page, huge|0xffffffff)
	check(e == 0 && n > 0 && n <= 4096 || e == unix.EFAULT, "getdents64 huge count: %d %v", n, e)
	unix.Close(d)

	// mincore: the range must be in the address space, and the vector has
	// one byte for each of its pages.
	_, _, e = unix.Syscall(unix.SYS_MINCORE, page+1, 4096, page)
	check(e == unix.EINVAL, "mincore unaligned: %v", e)
	_, _, e = unix.Syscall(unix.SYS_MINCORE, page, 1<<62, page)
	check(e == unix.ENOMEM, "mincore past the address space: %v", e)
	_, _, e = unix.Syscall(unix.SYS_MINCORE, page, 4096, page)
	check(e == 0 && buf[0]&1 == 1, "mincore: %v %d", e, buf[0])

	// sethostname: a name has at most 64 bytes.
	_, _, e = unix.Syscall(unix.SYS_SETHOSTNAME, page, huge, 0)
	check(e == unix.EINVAL || e == unix.EPERM, "sethostname huge: %v", e)

	// writev and sendmsg: the lengths are summed, not allocated. Linux may
	// take what precedes the hole.
	short := func(n uintptr, e unix.Errno) bool { return e == unix.EFAULT || e == 0 && n <= 4096 }
	iov := []unix.Iovec{{Base: &buf[0]}}
	var p [2]int
	must(unix.Pipe(p[:]))
	iov[0].SetLen(huge)
	n, _, e = unix.Syscall(unix.SYS_WRITEV, uintptr(p[1]), uintptr(unsafe.Pointer(&iov[0])), 1)
	check(short(n, e), "writev huge: %d %v", n, e)
	iov[0].SetLen(-1)
	_, _, e = unix.Syscall(unix.SYS_WRITEV, uintptr(p[1]), uintptr(unsafe.Pointer(&iov[0])), 1)
	check(e == unix.EINVAL, "writev negative: %v", e)
	unix.Close(p[0])
	unix.Close(p[1])

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	iov[0].SetLen(huge)
	msg := unix.Msghdr{Iov: &iov[0], Iovlen: 1}
	n, _, e = unix.Syscall(unix.SYS_SENDMSG, uintptr(fds[0]), uintptr(unsafe.Pointer(&msg)), 0)
	check(short(n, e), "sendmsg huge: %d %v", n, e)
	unix.Close(fds[0])
	unix.Close(fds[1])

	nl, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_ROUTE)
	must(err)
	_, _, e = unix.Syscall(unix.SYS_SENDMSG, uintptr(nl), uintptr(unsafe.Pointer(&msg)), 0)
	check(e == unix.EFAULT || e == unix.EMSGSIZE, "netlink sendmsg huge: %v", e)
	unix.Close(nl)
}
