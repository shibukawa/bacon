//go:build !windows && !darwin

package vfs

// hostNameOf does not know: isHostName reads the directory.
func hostNameOf(path, name string) (ok, known bool) { return false, false }
