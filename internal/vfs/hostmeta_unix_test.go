//go:build !windows

package vfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// TestHostMeta makes a symbolic link and a FIFO in a bind mount and changes
// the mode and times of a file: the host has them, and a new tree of the
// directory (the next start of the container) too.
func TestHostMeta(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := NewHostDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.Symlink("l", "../lib/x.js", 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Symlink("l", "y", 1, 1); err != EEXIST {
		t.Fatalf("second symlink: %v", err)
	}
	if _, err := root.Create("p", S_IFIFO|0o640, 0, 0); err != nil {
		t.Fatal(err)
	}
	f := root.Child("f")
	f.SetHostMode(0o4750)
	mt := time.Date(2001, 2, 3, 4, 5, 6, 7000, time.UTC)
	f.SetHostTimes(mt, mt)

	if got, err := os.Readlink(filepath.Join(dir, "l")); err != nil || got != "../lib/x.js" {
		t.Errorf("host link: %q, %v", got, err)
	}
	fi, err := os.Lstat(filepath.Join(dir, "p"))
	if err != nil || fi.Mode()&os.ModeNamedPipe == 0 || fi.Mode().Perm() != 0o640 {
		t.Errorf("host fifo: %v, %v", fi.Mode(), err)
	}
	fi, err = os.Stat(filepath.Join(dir, "f"))
	if err != nil || fi.Mode() != 0o750 || !fi.ModTime().Equal(mt) {
		t.Errorf("host file: %v %v, %v", fi.Mode(), fi.ModTime(), err)
	}
	if f.hostModified(fi) {
		t.Error("the new times look like a change by another program")
	}
	// Mode 0 still lets bacon read and write.
	f.SetHostMode(0)
	if fi, _ := os.Stat(filepath.Join(dir, "f")); fi.Mode() != 0o600 {
		t.Errorf("mode 0 on the host: %v", fi.Mode())
	}

	again, err := NewHostDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l := again.Child("l"); l == nil || !l.IsSymlink() || l.Target != "../lib/x.js" {
		t.Errorf("link read again: %+v", l)
	}
	if p := again.Child("p"); p == nil || p.Mode&S_IFMT != S_IFIFO {
		t.Errorf("fifo read again: %+v", p)
	}
	if f := again.Child("f"); f == nil || !f.Mtime.Equal(mt) {
		t.Errorf("file read again: %+v", f)
	}
	// Renaming and removing them works on the host.
	if err := Rename(again, "l", again, "l2"); err != nil {
		t.Fatal(err)
	}
	if err := again.Unlink("p"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "l2")); err != nil {
		t.Errorf("renamed link: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "p")); !os.IsNotExist(err) {
		t.Errorf("removed fifo: %v", err)
	}
	// Read-only mounts refuse links.
	again.FS.ReadOnly = true
	if _, err := again.Symlink("m", "x", 0, 0); err != EROFS {
		t.Errorf("link on a read-only mount: %v", err)
	}
}
