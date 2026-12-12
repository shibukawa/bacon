package vfs

import (
	"os"
	"syscall"
)

// openHost opens a regular host file. Unlike os.OpenFile it shares delete
// access: HostData keeps its handle after the guest closes the file, and
// without FILE_SHARE_DELETE Windows refuses to remove or rename a file that
// is open. Guests also expect to unlink files they still use.
//
// flag is os.O_RDONLY or os.O_RDWR, optionally with os.O_CREATE|os.O_EXCL
// (new file) or os.O_CREATE|os.O_TRUNC (new or emptied file).
func openHost(path string, flag int) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	access := uint32(syscall.GENERIC_READ)
	if flag&os.O_RDWR != 0 {
		access |= syscall.GENERIC_WRITE
	}
	mode := uint32(syscall.OPEN_EXISTING)
	switch {
	case flag&os.O_EXCL != 0:
		mode = syscall.CREATE_NEW
	case flag&os.O_CREATE != 0:
		mode = syscall.CREATE_ALWAYS
	}
	h, err := syscall.CreateFile(p, access,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, mode, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}
