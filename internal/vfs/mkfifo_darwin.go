package vfs

import (
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// mkfifoAt makes the FIFO name in the directory dir. Darwin's mkfifoat is
// not in x/sys: the FIFO is made by the path of dir as the kernel has it
// (F_GETPATH), which is where dir was opened, within the bind mount.
func mkfifoAt(dir int, name string) error {
	var buf [unix.PathMax]byte
	if _, _, e := unix.Syscall(unix.SYS_FCNTL, uintptr(dir), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return e
	}
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	return unix.Mkfifo(filepath.Join(string(buf[:n]), name), 0o644)
}
