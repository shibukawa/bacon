//go:build !windows

package vfs

import "os"

func isSharingViolation(error) bool { return false }

func syncHostDir(path string) {
	if d, err := os.Open(path); err == nil {
		d.Sync()
		d.Close()
	}
}

func openHost(path string, flag int) (*os.File, error) {
	return os.OpenFile(path, flag, 0o644)
}
