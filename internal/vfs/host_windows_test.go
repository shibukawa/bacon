package vfs

import (
	"fmt"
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
		t.Cleanup(n.Data.(*HostData).Close)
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
	defer d.(*HostData).Close()
	if _, err := d.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(upper); err != nil {
		t.Fatal(err)
	}
}

// Changing only the case of a name refers to the same host file.
func TestRenameCaseOnly(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "readme"), []byte("text"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if err := Rename(dir, "readme", dir, "README"); err != nil {
		t.Errorf("rename: %v", err)
	}
	ents, err := os.ReadDir(tmp)
	if err != nil || len(ents) != 1 || ents[0].Name() != "README" {
		t.Fatalf("host directory after rename: %v, %v", ents, err)
	}
}

// Windows refuses to rename a directory while a file below it is open.
func TestRenameDirOpenHandle(t *testing.T) {
	tmp := t.TempDir()
	root, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	mkdir := func(parent *Inode, name string) *Inode {
		t.Helper()
		d, err := parent.Create(name, S_IFDIR|0o755, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	old := mkdir(root, "old")
	sub := mkdir(old, "sub")
	f, err := sub.Create("f", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	data := f.Data.(*HostData)
	defer data.Close()
	if _, err := data.WriteAt([]byte("one"), 0); err != nil {
		t.Fatal(err)
	}

	// Guest threads keep reading while the directory moves.
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		b := make([]byte, 3)
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, err := data.ReadAt(b, 0); err != nil || string(b) != "one" || data.Size() != 3 {
				done <- fmt.Errorf("read %q, %v", b, err)
				return
			}
		}
	}()
	names := []string{"old", "new"}
	for i := range 50 {
		if err := Rename(root, names[i%2], root, names[(i+1)%2]); err != nil {
			t.Fatalf("rename %d: %v", i, err)
		}
	}
	if err := Rename(root, "old", root, "new"); err != nil {
		t.Fatal(err)
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// The open file, new files and removal all use the new location.
	if _, err := data.WriteAt([]byte("two"), 3); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "new", "sub", "f")); err != nil || string(b) != "onetwo" {
		t.Fatalf("host file: %q, %v", b, err)
	}
	g, err := sub.Create("g", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatalf("create below the renamed directory: %v", err)
	}
	g.Data.(*HostData).Close()
	if err := sub.Unlink("f"); err != nil {
		t.Fatalf("unlink below the renamed directory: %v", err)
	}
	b := make([]byte, 6)
	if _, err := data.ReadAt(b, 0); err != nil || string(b) != "onetwo" {
		t.Fatalf("read after unlink: %q, %v", b, err)
	}
}
