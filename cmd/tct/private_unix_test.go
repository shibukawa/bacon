//go:build unix

package main

import (
	"os"
	"testing"
)

// checkPrivate checks that only the user can open path.
func checkPrivate(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if m := fi.Mode().Perm(); m&0o077 != 0 {
		t.Errorf("access to %s: %v", path, m)
	}
}
