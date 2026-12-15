package vfs

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// layer writes the changes since s to a file and returns it with its entries.
func layer(t *testing.T, s *Snapshot) (*os.File, []string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "l.tar"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	tw := tar.NewWriter(f)
	if _, err := s.WriteDiff(tw, func(p string) bool { return p == "/skip" }); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	f.Seek(0, 0)
	var names []string
	for tr := tar.NewReader(f); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, string(h.Typeflag)+h.Name)
	}
	return f, names
}

func put(t *testing.T, root *Inode, p, data string) *Inode {
	t.Helper()
	w := Walker{Root: root}
	dir, name, child, err := w.LookupParent(root, p)
	if err != nil {
		t.Fatal(err)
	}
	if child == nil {
		if child, err = dir.Create(name, S_IFREG|0o644, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	wd, err := child.Writable()
	if err != nil {
		t.Fatal(err)
	}
	wd.Truncate(0)
	wd.WriteAt([]byte(data), 0)
	return child
}

func get(root *Inode, p string) string {
	n, err := Walker{Root: root}.Lookup(root, p, false)
	if err != nil {
		return "!" + err.Error()
	}
	if n.IsSymlink() {
		return "->" + n.Target
	}
	if n.Data == nil {
		return "/"
	}
	b := make([]byte, n.Size())
	n.Data.ReadAt(b, 0)
	return string(b)
}

func TestDiffRoundTrip(t *testing.T) {
	base := NewDir(NewFS(""), 0o755)
	s0 := TakeSnapshot(base)
	for _, d := range []string{"a", "gone", "swap", "keep"} {
		base.Create(d, S_IFDIR|0o755, 0, 0)
	}
	put(t, base, "/a/one", "1")
	put(t, base, "/a/two", "2")
	put(t, base, "/gone/x", "x")
	put(t, base, "/swap/old", "old")
	put(t, base, "/keep/k", "k")
	l1, _ := layer(t, s0)

	root := NewDir(NewFS(""), 0o755)
	if err := ApplyLayer(root, l1); err != nil {
		t.Fatal(err)
	}
	s := TakeSnapshot(root)
	if _, names := layer(t, s); len(names) != 0 {
		t.Fatalf("unchanged tree produced %v", names)
	}
	put(t, root, "/a/one", "changed")
	root.Child("a").Unlink("two")
	root.RemoveChild("gone")
	root.RemoveChild("swap")
	root.Create("swap", S_IFDIR|0o700, 5, 6)
	n := put(t, root, "/swap/new", "new")
	root.Child("swap").SetChild("hard", n)
	put(t, root, "/skip", "secret")
	ln, _ := root.Create("link", S_IFLNK|0o777, 0, 0)
	ln.Target = "a/one"
	ln.Xattr = map[string][]byte{"user.t": []byte("v")}
	l2, names := layer(t, s)
	got := strings.Join(names, " ")
	if strings.Contains(got, "skip") || strings.Contains(got, "keep") {
		t.Errorf("unexpected entries: %s", got)
	}

	again := NewDir(NewFS(""), 0o755)
	for _, l := range []*os.File{l1, l2} {
		if err := ApplyLayer(again, l); err != nil {
			t.Fatal(err)
		}
	}
	for p, want := range map[string]string{
		"/a/one": "changed", "/a/two": "!" + ENOENT.Error(), "/gone": "!" + ENOENT.Error(),
		"/swap/old": "!" + ENOENT.Error(), "/swap/new": "new", "/swap/hard": "new",
		"/keep/k": "k", "/link": "->a/one",
	} {
		if v := get(again, p); v != want {
			t.Errorf("%s = %q, want %q (layer: %s)", p, v, want, got)
		}
	}
	sw := again.Child("swap")
	if sw.Mode&0o7777 != 0o700 || sw.UID != 5 || sw.GID != 6 {
		t.Errorf("swap: mode %o uid %d gid %d", sw.Mode, sw.UID, sw.GID)
	}
	if sw.Child("new") != sw.Child("hard") {
		t.Error("hard link lost")
	}
	if !bytes.Equal(again.Child("link").Xattr["user.t"], []byte("v")) {
		t.Error("xattr lost")
	}
}

func TestStoredTree(t *testing.T) {
	dir := t.TempDir()
	root, err := NewStoredTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	root.Create("d", S_IFDIR|0o750, 1, 2)
	put(t, root, "/d/f", "data")
	put(t, root, "/tmp", "x")
	root.Unlink("tmp")
	if err := SaveTree(dir, root); err != nil {
		t.Fatal(err)
	}
	if fs, _ := os.ReadDir(filepath.Join(dir, "data")); len(fs) != 1 {
		t.Errorf("%d data files left, want 1", len(fs))
	}
	again, err := LoadTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if v := get(again, "/d/f"); v != "data" {
		t.Errorf("d/f = %q", v)
	}
	put(t, again, "/d/g", "more") // must not reuse f's file
	if v := get(again, "/d/f"); v != "data" {
		t.Errorf("d/f = %q after writing d/g", v)
	}
	again.FS.CloseFiles()
}
