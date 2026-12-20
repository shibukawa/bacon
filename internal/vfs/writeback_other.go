//go:build !linux

package vfs

import "os"

// writebackHost starts writing a range of a host file to disk. Other systems
// have no call that only starts it; they write back on their own.
func writebackHost(f *os.File, off, n int64) {}
