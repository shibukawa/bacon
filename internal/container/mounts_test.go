package container

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

func TestParseTmpfs(t *testing.T) {
	got, err := ParseTmpfs("/run", "size=64m,mode=750,uid=5,gid=6,ro,noexec")
	want := Tmpfs{Guest: "/run", Mode: 0o750, UID: 5, GID: 6, ReadOnly: true, Options: "ro,size=64m,mode=750,uid=5,gid=6,noexec", Size: 64 << 20}
	if err != nil || got != want {
		t.Errorf("%+v, %v", got, err)
	}
	if got, err := ParseTmpfs("/t", ""); err != nil || got.Mode != 0o1777 || got.Options != "rw" {
		t.Errorf("%+v, %v", got, err)
	}
	for _, bad := range []string{"mode=9", "size", "nope", "uid=x"} {
		if _, err := ParseTmpfs("/t", bad); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
	if _, err := ParseTmpfs("t", ""); err == nil {
		t.Error("relative path: no error")
	}
}

// A new volume gets the files of the image at its mount point.
func TestCopyUp(t *testing.T) {
	c := &Container{Root: vfs.NewDir(vfs.NewFS(""), 0o755)}
	data, err := c.MkdirAll("/data/sub")
	if err != nil {
		t.Fatal(err)
	}
	f, err := data.Create("f", S_IFREG|0o640, 7, 8)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := f.Writable()
	w.WriteAt([]byte("hello"), 0)
	vol, old := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(old, "mine"), nil, 0o644)
	c.Spec.Binds = []Bind{{Host: vol, Guest: "/data", Populate: true}, {Host: old, Guest: "/data/sub", Populate: true}}
	if !c.Spec.Binds[0].NeedsCopyUp() || c.Spec.Binds[1].NeedsCopyUp() {
		t.Error("only the empty volume needs the files")
	}
	if err := c.mountBinds(); err != nil {
		t.Fatal(err)
	}
	walk := vfs.Walker{Root: c.Root}
	n, err := walk.Lookup(c.Root, "/data/sub/mine", true)
	if err != nil || n == nil {
		t.Error("the volume with files lost them:", err)
	}
	if n, err = walk.Lookup(c.Root, "/data", true); err != nil {
		t.Fatal(err)
	}
	g := n.Entries()["sub"]
	if g == nil {
		t.Fatal("no directory in the volume")
	}
	c.unmountBinds()
	if b, err := os.ReadFile(filepath.Join(vol, "sub", "f")); err != nil || string(b) != "hello" {
		t.Errorf("file in the volume: %q, %v", b, err)
	}
	if ents, _ := os.ReadDir(old); len(ents) != 1 {
		t.Errorf("the volume with files got %v", ents)
	}
}

func TestGroups(t *testing.T) {
	c := &Container{Root: vfs.NewDir(vfs.NewFS(""), 0o755)}
	etc, err := c.MkdirAll("/etc")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"passwd": "root:x:0:0::/:\nme:x:5:50::/:\n",
		"group":  "root:x:0:\nme:x:50:\naudio:x:63:me,you\nvideo:x:44:you\n",
	} {
		f, err := etc.Create(name, S_IFREG|0o644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		w, _ := f.Writable()
		w.WriteAt([]byte(text), 0)
	}
	for _, tc := range []struct {
		user string
		add  string
		want []uint32
	}{
		{"me", "", []uint32{50, 63}}, {"5", "", []uint32{50, 63}}, {"me:50", "", []uint32{50}},
		{"me", "video 99", []uint32{50, 63, 44, 99}}, {"me", "nope", nil},
	} {
		c.Spec.GroupAdd = strings.Fields(tc.add)
		got, err := c.groups(tc.user, 50)
		if (err != nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
			t.Errorf("%s +%s: %v, %v", tc.user, tc.add, got, err)
		}
	}
}
