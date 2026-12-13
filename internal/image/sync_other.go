//go:build !darwin && !windows

package image

import "os"

// syncFile writes f's data to the disk before it replaces another file.
func syncFile(f *os.File) error { return f.Sync() }
