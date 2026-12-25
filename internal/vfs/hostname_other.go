//go:build !windows

package vfs

import (
	"os"
	"path/filepath"
)

// isHostName reports whether the existing file path is called name, not just
// the same in another case (case-insensitive file systems).
func isHostName(path, name string) bool {
	if ok, known := hostNameOf(path, name); known {
		return ok
	}
	return listsHostName(path, name)
}

// listsHostName is isHostName by the names of path's directory: all of them,
// for each file asked about.
func listsHostName(path, name string) bool {
	d, err := os.Open(filepath.Dir(filepath.Clean(path)))
	if err != nil {
		return false
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return false
	}
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}
