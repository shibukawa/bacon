//go:build !windows && !linux && !darwin

package vfs

import (
	"errors"
	"os"
)

// punchHost makes a range of a host file zeros without keeping space for it.
// Not done on this OS.
func punchHost(f *os.File, off, n int64) error { return errors.ErrUnsupported }
