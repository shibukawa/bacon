//go:build !windows

package vfs

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func chmodHost(path string, perm uint32) error { return os.Chmod(path, os.FileMode(perm)) }

func utimesHost(path string, atime, mtime time.Time, nofollow bool) error {
	ts := []unix.Timespec{unix.NsecToTimespec(atime.UnixNano()), unix.NsecToTimespec(mtime.UnixNano())}
	flags := 0
	if nofollow {
		flags = unix.AT_SYMLINK_NOFOLLOW
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, ts, flags)
}

func symlinkHost(target, path string) error { return os.Symlink(target, path) }

func mkfifoHost(path string, perm uint32) error {
	if err := unix.Mkfifo(path, perm); err != nil {
		return &os.PathError{Op: "mkfifo", Path: path, Err: err}
	}
	return chmodHost(path, perm) // past the umask
}
