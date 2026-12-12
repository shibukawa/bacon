package vfs

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/shibukawa/tct/internal/linux"
)

// Files on a bind mount keep their host handle open; removing and renaming
// them must work anyway.
func TestHostFileOpenHandle(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "existing"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	// Release the handles of removed files before TempDir is cleaned up.
	closeData := func(n *Inode) {
		t.Cleanup(func() { n.Data.(*HostData).f.Close() })
	}
	read := func(n *Inode, want string) {
		t.Helper()
		b := make([]byte, len(want))
		if _, err := n.Data.ReadAt(b, 0); err != nil || string(b) != want {
			t.Fatalf("read %q, %v; want %q", b, err, want)
		}
	}
	gone := func(name string) {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(tmp, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still on the host: %v", name, err)
		}
	}
	create := func(name, content string) *Inode {
		t.Helper()
		n, err := dir.Create(name, S_IFREG|0o644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		closeData(n)
		if _, err := n.Data.(*HostData).WriteAt([]byte(content), 0); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Created by the guest: unlink, keep using it, reuse the name.
	a := create("a", "first")
	if err := dir.Unlink("a"); err != nil {
		t.Fatalf("unlink created file: %v", err)
	}
	gone("a")
	read(a, "first")
	read(create("a", "second"), "second")

	// Present before the mount and opened by a read.
	e := dir.Child("existing")
	read(e, "old")
	closeData(e)
	if err := dir.Unlink("existing"); err != nil {
		t.Fatalf("unlink existing file: %v", err)
	}
	gone("existing")

	// Rename over another open file (the usual "write temp, rename" save).
	c := create("c.tmp", "new")
	if err := Rename(dir, "c.tmp", dir, "a"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	gone("c.tmp")
	read(c, "new")
	if b, err := os.ReadFile(filepath.Join(tmp, "a")); err != nil || string(b) != "new" {
		t.Fatalf("host file after rename: %q, %v", b, err)
	}
}

// A container's writable layer is deleted while its files are still open.
func TestRemoveUpperOpenHandle(t *testing.T) {
	upper := filepath.Join(t.TempDir(), "upper")
	if err := os.Mkdir(upper, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := NewFS(upper).newData()
	if err != nil {
		t.Fatal(err)
	}
	defer d.(*HostData).f.Close()
	if _, err := d.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(upper); err != nil {
		t.Fatal(err)
	}
}
