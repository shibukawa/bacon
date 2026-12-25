package vfs

import (
	"bytes"
	"path/filepath"
	"syscall"
	"unsafe"
)

// hostNameOf tells whether the file path is called name by the path that
// macOS keeps for an open file (F_GETPATH), with its names as on disk: one
// call, where reading the directory for each of the files that a program
// makes in it took quadratic time (3000 new files, a minute). It does not
// know (known false) for what it cannot open, and for files of several
// names, whose path may be another's.
func hostNameOf(path, name string) (ok, known bool) {
	const (
		symlink    = 0x200000 // O_SYMLINK: the link itself
		getPath    = 50       // F_GETPATH
		maxPathLen = 1024     // MAXPATHLEN
	)
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC|symlink, 0)
	if err != nil {
		return false, false // a socket, say
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Nlink > 1 && st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return false, false
	}
	buf := make([]byte, maxPathLen)
	if r, _ := fcntl.CallVariadic(uintptr(fd), getPath, uintptr(unsafe.Pointer(&buf[0]))); int32(r) == -1 {
		return false, false
	}
	p, _, _ := bytes.Cut(buf, []byte{0})
	return filepath.Base(string(p)) == name, true
}
