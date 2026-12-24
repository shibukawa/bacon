package vfs

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"

	. "github.com/shibukawa/bacon/internal/linux"
)

// openHost opens a regular host file. Unlike os.OpenFile it shares delete
// access: without FILE_SHARE_DELETE Windows refuses to remove or rename a
// file that is open, which guests and other programs expect to work.
//
// flag is os.O_RDONLY or os.O_RDWR, optionally with os.O_CREATE|os.O_EXCL
// (new file) or os.O_CREATE|os.O_TRUNC (new or emptied file).
func openHost(path string, flag int) (*os.File, error) {
	if brokered(path) {
		return askOpenFile(path, flag)
	}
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

// HostErrno is the Linux errno for a Windows error that has one, else nil.
func HostErrno(err error) error {
	var e syscall.Errno
	if !errors.As(err, &e) {
		return nil
	}
	switch e {
	case 39, 112: // ERROR_HANDLE_DISK_FULL, ERROR_DISK_FULL
		return ENOSPC
	case 4: // ERROR_TOO_MANY_OPEN_FILES
		return ENFILE
	case 19: // ERROR_WRITE_PROTECT
		return EROFS
	case 206: // ERROR_FILENAME_EXCED_RANGE
		return ENAMETOOLONG
	case 145: // ERROR_DIR_NOT_EMPTY
		return ENOTEMPTY
	case 267: // ERROR_DIRECTORY
		return ENOTDIR
	case 223: // ERROR_FILE_TOO_LARGE
		return EFBIG
	case 1295: // ERROR_DISK_QUOTA_EXCEEDED
		return EDQUOT
	case 1921: // ERROR_CANT_RESOLVE_FILENAME: a loop of symbolic links
		return ELOOP
	}
	return nil
}

// isSharingViolation reports that another program has the file open without
// sharing the access we need.
func isSharingViolation(err error) bool {
	return errors.Is(err, syscall.Errno(32)) // ERROR_SHARING_VIOLATION
}

// syncHostDir flushes a directory's entries.
func syncHostDir(path string) {
	if brokered(path) {
		h, err := askOpen(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_DIRECTORY_FILE)
		if err == nil {
			windows.FlushFileBuffers(h)
			windows.CloseHandle(h)
		}
		return
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return
	}
	syscall.FlushFileBuffers(h)
	syscall.CloseHandle(h)
}
