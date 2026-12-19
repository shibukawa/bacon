package vfs

import (
	"archive/tar"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

func TestChanges(t *testing.T) {
	src := NewDir(NewFS(""), 0o755)
	s0 := TakeSnapshot(src)
	for _, d := range []string{"a", "gone", "swap", "keep", "etc", "mode"} {
		src.Create(d, S_IFDIR|0o755, 0, 0)
	}
	put(t, src, "/a/one", "1")
	put(t, src, "/a/two", "2")
	put(t, src, "/gone/x", "x")
	put(t, src, "/swap/old", "old")
	put(t, src, "/keep/k", "k")
	put(t, src, "/mode/f", "f")
	put(t, src, "/file", "becomes a directory")
	l1, _ := layer(t, s0)

	// The image and a container made from it, from the same layer.
	tree := func() *Inode {
		root := NewDir(NewFS(""), 0o755)
		if err := ApplyLayerID(root, l1, 7); err != nil {
			t.Fatal(err)
		}
		return root
	}
	base, now := tree(), tree()
	if c, err := Changes(base, now, nil); err != nil || len(c) != 0 {
		t.Fatalf("unchanged: %v %v", c, err)
	}
	put(t, now, "/a/one", "changed")
	now.Child("a").Unlink("two")
	now.RemoveChild("gone")
	n := put(t, now, "/swap/new", "new")
	now.Child("swap").Unlink("old")
	now.Child("swap").SetChild("hard", n)
	put(t, now, "/etc/hosts", "skipped")
	now.Child("mode").Child("f").Mode = S_IFREG | 0o600
	now.RemoveChild("file")
	d, _ := now.Create("file", S_IFDIR|0o755, 0, 0)
	d.Create("sub", S_IFDIR|0o755, 0, 0)
	skip := func(p string) bool { return p == "/etc/hosts" }

	c, err := Changes(base, now, skip)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range c {
		got = append(got, fmt.Sprintf("%d %s", x.Kind, x.Path))
	}
	want := "0 /a|0 /a/one|2 /a/two|0 /file|1 /file/sub|2 /gone|0 /mode|0 /mode/f|0 /swap|1 /swap/hard|1 /swap/new|2 /swap/old"
	if s := strings.Join(got, "|"); s != want {
		t.Errorf("changes:\n%s\nwant:\n%s", s, want)
	}

	f, err := os.Create(filepath.Join(t.TempDir(), "l2.tar"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	if ok, err := WriteChanges(tw, base, now, skip); err != nil || !ok {
		t.Fatal(ok, err)
	}
	tw.Close()
	again := tree()
	if err := ApplyLayer(again, f); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"/a/one": "changed", "/a/two": "!" + ENOENT.Error(), "/gone": "!" + ENOENT.Error(),
		"/swap/old": "!" + ENOENT.Error(), "/swap/new": "new", "/swap/hard": "new",
		"/keep/k": "k", "/etc/hosts": "!" + ENOENT.Error(), "/file/sub": "/",
	} {
		if v := get(again, p); v != want {
			t.Errorf("%s = %q, want %q", p, v, want)
		}
	}
	if m := again.Child("mode").Child("f").Mode; m != S_IFREG|0o600 {
		t.Errorf("mode %o", m)
	}
}
