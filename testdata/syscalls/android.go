package main

import (
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// What Android's runtime relies on, found by booting its x86_64 image.

func init() {
	checks["pathchmod"] = checkPathChmod
	checks["map32bit"] = checkMap32Bit
}

// checkPathChmod: init makes its sockets (/dev/socket/property_service)
// 0666 with bionic's fchmod of an O_PATH descriptor, which fails with EBADF
// as on Linux and falls back to chmod of /proc/self/fd/N: that changes the
// socket.
func checkPathChmod() {
	const p = "/tmp/pathchmod.sock"
	os.Remove(p)
	s, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	defer unix.Close(s)
	must(unix.Bind(s, &unix.SockaddrUnix{Name: p}))
	must(unix.Chmod(p, 0o600))
	fd, err := unix.Open(p, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	must(err)
	defer unix.Close(fd)
	check(unix.Fchmod(fd, 0o666) == unix.EBADF, "fchmod of O_PATH: not EBADF")
	must(unix.Chmod(fmt.Sprint("/proc/self/fd/", fd), 0o666))
	var st unix.Stat_t
	must(unix.Lstat(p, &st))
	check(st.Mode == unix.S_IFSOCK|0o666, "socket's mode %o after chmod through /proc/self/fd", st.Mode)
}

// checkMap32Bit: ART maps what it keeps in 32 bits with MAP_32BIT on
// x86-64: below 2 GiB.
func checkMap32Bit() {
	if runtime.GOARCH != "amd64" {
		return
	}
	const map32 = 0x40
	for range 3 {
		b, err := unix.Mmap(-1, 0, 0x4000, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|map32)
		must(err)
		addr := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
		check(addr >= 0x4000_0000 && addr+0x4000 <= 0x8000_0000, "MAP_32BIT mapped at %#x", addr)
		b[0] = 1
	}
}
