//go:build arm64 && (darwin || linux)

package native

import (
	"syscall"
	"unsafe"
)

//go:noescape
func flushICache(addr, n uintptr)

func newPage(n int) ([]byte, error) {
	return syscall.Mmap(-1, 0, n, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

func writable(p []byte) error {
	return syscall.Mprotect(p, syscall.PROT_READ|syscall.PROT_WRITE)
}

// executable makes p executable, with code in its first n bytes.
func executable(p []byte, n int) error {
	if err := syscall.Mprotect(p, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		return err
	}
	flushICache(uintptr(unsafe.Pointer(&p[0])), uintptr(n))
	return nil
}
