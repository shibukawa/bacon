//go:build !darwin && !linux

package vfs

import "errors"

// cloneDir makes the empty directory dst a copy of the directory src. Not
// done on this OS yet: the caller copies file by file.
func cloneDir(src, dst string) error { return errors.ErrUnsupported }
