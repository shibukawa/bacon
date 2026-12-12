//go:build !windows

package vfs

import "os"

func openHost(path string, flag int) (*os.File, error) {
	return os.OpenFile(path, flag, 0o644)
}
