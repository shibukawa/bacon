//go:build !darwin

package vfs

import "os"

// syncHostFile makes what a guest wrote to f durable, for fsync, fdatasync
// and O_DSYNC. Only macOS has a choice; see fsync_darwin.go.
func syncHostFile(f *os.File) error { return f.Sync() }
