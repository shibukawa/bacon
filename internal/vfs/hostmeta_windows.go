package vfs

import (
	"errors"
	"os"
	"time"
)

// Windows files have no Linux mode: the mode stays in the tree (os.Chmod
// would only change the read-only attribute).
func chmodHost(path string, perm uint32) error { return errors.ErrUnsupported }

func utimesHost(path string, atime, mtime time.Time, nofollow bool) error {
	if nofollow {
		return errors.ErrUnsupported
	}
	return os.Chtimes(path, atime, mtime)
}

// Symbolic links need a privilege or developer mode on Windows, and Linux
// targets are not Windows paths: links stay in the tree.
func symlinkHost(target, path string) error { return errors.ErrUnsupported }

func mkfifoHost(path string, perm uint32) error { return errors.ErrUnsupported }
