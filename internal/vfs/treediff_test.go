package vfs

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// putDeep is put, which makes the directories.
func putDeep(t *testing.T, root *Inode, p, data string) {
	t.Helper()
	dirs := strings.Split(strings.Trim(path.Dir(p), "/"), "/")
	n := root
	for _, d := range dirs {
		if d == "" {
			continue
		}
		c := n.Entries()[d]
		if c == nil {
			var err error
			if c, err = n.Create(d, S_IFDIR|0o755, 0, 0); err != nil {
				t.Fatal(err)
			}
		}
		n = c
	}
	put(t, root, p, data)
}

func TestChanges(t *testing.T) {
	f, _ := layer(t, func() *Snapshot {
		root := NewDir(NewFS(""), 0o755)
		s := TakeSnapshot(root)
		for _, p := range []string{"/etc/same", "/etc/changed", "/etc/gone", "/etc/mode", "/etc/replaced", "/quiet/x", "/skip"} {
			putDeep(t, root, p, "data of "+p)
		}
		return s
	}())
	tree := func() *Inode {
		root := NewDir(NewFS(""), 0o755)
		if err := Extract(root, f, nil); err != nil {
			t.Fatal(err)
		}
		return root
	}
	base, root := tree(), tree()
	none := func(string) bool { return false }
	if c := SnapshotOf(base, root).Changes(none); len(c) != 0 {
		t.Fatalf("unchanged: %v", c)
	}
	for _, n := range root.Entries() {
		if n.IsDir() {
			n.Mtime = n.Mtime.Add(time.Second) // as of another extraction
		}
	}
	if _, names := layer(t, SnapshotOf(base, root)); len(names) != 0 {
		t.Errorf("layer without changes: %v", names)
	}
	etc := root.Entries()["etc"]
	putDeep(t, root, "/etc/changed", "DATA of /etc/changed")
	etc.Entries()["mode"].Mode ^= 0o111
	etc.RemoveChild("gone")
	etc.RemoveChild("replaced")
	putDeep(t, root, "/etc/replaced/in", "x")
	putDeep(t, root, "/new/dir/f", "x")
	putDeep(t, root, "/skip2", "x")
	var got []string
	for _, c := range SnapshotOf(base, root).Changes(func(p string) bool { return p == "/skip2" }) {
		got = append(got, fmt.Sprintf("%c %s", "CAD"[c.Kind], c.Path))
	}
	want := []string{"C /etc", "C /etc/changed", "D /etc/gone", "C /etc/mode", "C /etc/replaced", "A /etc/replaced/in", "A /new", "A /new/dir", "A /new/dir/f"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}
