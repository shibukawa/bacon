//go:build !linux && !windows && !darwin

package vfs

import "errors"

// mkfifoAt is missing: FIFOs exist only in the container.
func mkfifoAt(dir int, name string) error { return errors.ErrUnsupported }
