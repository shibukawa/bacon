//go:build !windows

package vfs

import (
	"errors"
	"os"
	"syscall"

	. "github.com/shibukawa/bacon/internal/linux"
)

func isSharingViolation(error) bool { return false }

// HostErrno is the Linux errno for a host error that has one, else nil. The
// host's file descriptors running out is ENFILE in the guest: a limit of
// the system, not of the process.
func HostErrno(err error) error {
	var e syscall.Errno
	if !errors.As(err, &e) {
		return nil
	}
	switch e {
	case syscall.ENOSPC:
		return ENOSPC
	case syscall.EDQUOT:
		return EDQUOT
	case syscall.EMFILE, syscall.ENFILE:
		return ENFILE
	case syscall.EROFS:
		return EROFS
	case syscall.ENAMETOOLONG:
		return ENAMETOOLONG
	case syscall.ENOTDIR:
		return ENOTDIR
	case syscall.EISDIR:
		return EISDIR
	case syscall.ELOOP:
		return ELOOP
	case syscall.ENOTEMPTY:
		return ENOTEMPTY
	case syscall.EFBIG:
		return EFBIG
	case syscall.ETXTBSY:
		return ETXTBSY
	}
	return nil
}

func syncHostDir(path string) {
	if d, err := os.Open(path); err == nil {
		syncHostFile(d)
		d.Close()
	}
}

func openHost(path string, flag int) (*os.File, error) {
	return os.OpenFile(path, flag, 0o644)
}

// StatHost is os.Stat; on Windows the server may have to do it.
func StatHost(path string) (os.FileInfo, error) { return os.Stat(path) }

// EmptyHostDir reports whether dir, a bind mount, has no files.
func EmptyHostDir(dir string) bool { return emptyDir(dir) }
