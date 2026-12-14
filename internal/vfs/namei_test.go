package vfs

import (
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// stranger may search no directory that is closed to some.
type stranger struct{ asked int }

func (s *stranger) Search(*Inode) error { s.asked++; return EACCES }

func TestSearchPermission(t *testing.T) {
	root := NewDir(NewFS(""), 0o755)
	mk := func(dir *Inode, name string, mode uint32) *Inode {
		n := NewInode(root.FS, mode)
		n.Parent = dir
		if n.IsDir() {
			n = NewDir(root.FS, mode&0o7777)
		}
		dir.SetChild(name, n)
		return n
	}
	open, shut := mk(root, "open", S_IFDIR|0o755), mk(root, "shut", S_IFDIR|0o700)
	mk(open, "f", S_IFREG|0o600)
	mk(shut, "f", S_IFREG|0o644)
	mk(open, "link", S_IFLNK|0o777).Target = "/shut/f"
	magic := mk(open, "magic", S_IFLNK|0o777)
	magic.Magic = func() *Inode { return shut }

	s := &stranger{}
	w := Walker{Root: root, Caller: s}
	for _, tt := range []struct {
		path string
		want error
	}{
		{"/open/f", nil},
		{"/shut", nil},
		{"/shut/", nil},
		{"/shut/f", EACCES},
		{"/shut/missing", EACCES},
		{"/shut/.", EACCES},
		{"/shut/..", EACCES},
		{"/open/link", EACCES},
		{"/open/magic", nil},
		{"/open/magic/f", EACCES},
	} {
		if _, err := w.Lookup(root, tt.path, true); err != tt.want {
			t.Errorf("%s: %v, want %v", tt.path, err, tt.want)
		}
		if _, err := (Walker{Root: root}).Lookup(root, tt.path, true); err != nil && tt.path != "/shut/missing" {
			t.Errorf("%s without a caller: %v", tt.path, err)
		}
	}
	if _, _, _, err := w.LookupParent(root, "/shut/new"); err != EACCES {
		t.Errorf("parent of an entry: %v", err)
	}
	if _, _, _, err := w.LookupParent(shut, "new"); err != EACCES {
		t.Errorf("relative to a closed directory: %v", err)
	}
	magic.Guard = func(Caller) error { return EPERM }
	if _, err := w.Lookup(root, "/open/magic", true); err != EPERM {
		t.Errorf("guarded link: %v", err)
	}
	s.asked = 0
	w.Lookup(root, "/open/f", true)
	if s.asked != 0 {
		t.Error("asked about a directory open to all")
	}
}

func BenchmarkLookup(b *testing.B) {
	root := NewDir(NewFS(""), 0o755)
	d := root
	for _, p := range []string{"usr", "lib", "python3", "site-packages", "pkg"} {
		n := NewDir(root.FS, 0o755)
		d.SetChild(p, n)
		d = n
	}
	w := Walker{Root: root, Caller: &stranger{}}
	for i := 0; i < b.N; i++ {
		if _, err := w.Lookup(root, "/usr/lib/python3/site-packages/pkg", true); err != nil {
			b.Fatal(err)
		}
	}
}
