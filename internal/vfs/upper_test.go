package vfs

import (
	"os"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// upperFiles counts the files of the writable layer, on the disk and open.
func upperFiles(t *testing.T, fs *FS) (disk, open int) {
	t.Helper()
	ents, err := os.ReadDir(fs.Upper)
	if err != nil {
		t.Fatal(err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return len(ents), len(fs.open)
}

func newUpperFile(t *testing.T, dir *Inode, name string) *Inode {
	t.Helper()
	c, err := dir.Create(name, S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w, err := c.Writable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteAt([]byte("data"), 0); err != nil {
		t.Fatal(err)
	}
	return c
}

// A file of the writable layer goes from the disk, and is closed, once
// nothing reaches it: not when the container stops.
func TestUpperFileRemoved(t *testing.T) {
	fs := NewFS(t.TempDir())
	root := NewDir(fs, 0o755)
	want := func(what string, disk, open int) {
		t.Helper()
		if d, o := upperFiles(t, fs); d != disk || o != open {
			t.Errorf("%s: %d files on the disk and %d open, want %d and %d", what, d, o, disk, open)
		}
	}

	newUpperFile(t, root, "a")
	want("created", 1, 1)
	if err := root.Unlink("a"); err != nil {
		t.Fatal(err)
	}
	want("unlinked", 0, 0)

	// Open while it loses its name: it goes with the last user.
	b := newUpperFile(t, root, "b")
	release, err := b.Open(false)
	if err != nil {
		t.Fatal(err)
	}
	root.Unlink("b")
	want("unlinked while open", 1, 1)
	buf := make([]byte, 4)
	if n, err := b.Contents().ReadAt(buf, 0); n != 4 || string(buf) != "data" {
		t.Errorf("unlinked file read %q, %v", buf[:n], err)
	}
	release()
	want("closed", 0, 0)

	// Replaced by a rename.
	newUpperFile(t, root, "c")
	newUpperFile(t, root, "d")
	if err := Rename(root, "d", root, "c"); err != nil {
		t.Fatal(err)
	}
	want("replaced", 1, 1)
	if c := root.Child("c"); c == nil || c.Nlink != 1 {
		t.Error("renamed file lost")
	}

	// A hard link keeps it.
	e := newUpperFile(t, root, "e")
	root.HardLink("f", e)
	root.Unlink("e")
	want("one of two links gone", 2, 2)
	root.Unlink("f")
	want("both links gone", 1, 1)

	// A mapping, which is not counted, keeps it too.
	g := newUpperFile(t, root, "g")
	g.SetMapped()
	root.Unlink("g")
	want("mapped", 2, 2)
}
