//go:build !darwin && !linux

package vfs

import (
	"errors"
	"os"
)

// punchHole frees the blocks of a range of f. Not done on this OS yet: the
// caller writes zeros.
func punchHole(f *os.File, off, n int64) error { return errors.ErrUnsupported }

const punchBlock = 1
