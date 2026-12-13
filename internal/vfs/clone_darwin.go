package vfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// cloneDir makes the empty or missing directory dst a copy of the directory
// src, with all that is in it, sharing the files' blocks until they are
// written (APFS clones: one call for the whole tree, much faster than file by
// file). It fails with errors.ErrUnsupported where that cannot be done.
func cloneDir(src, dst string) error {
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.ErrUnsupported // not empty
	}
	err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
		os.Mkdir(dst, 0o755)
		return errors.ErrUnsupported
	}
	return err
}
