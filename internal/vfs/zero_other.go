//go:build !windows && !linux

package vfs

import (
	"errors"
	"os"
)

// punchHost makes a range of a host file zeros without keeping space for it.
// Not done on this OS: macOS wants whole blocks.
func punchHost(f *os.File, off, n int64) error { return errors.ErrUnsupported }
