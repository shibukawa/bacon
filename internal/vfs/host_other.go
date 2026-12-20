//go:build !windows

package vfs

import "os"

func isSharingViolation(error) bool { return false }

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
