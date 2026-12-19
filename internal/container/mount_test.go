package container

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// VS Code names the mount of the project before that of its parent directory.
func TestNestedBinds(t *testing.T) {
	project, parent, file := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "f")
	for _, f := range []string{filepath.Join(project, "in-project"), filepath.Join(parent, "in-parent"), file} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := &Container{Root: vfs.NewDir(vfs.NewFS(""), 0o755)}
	c.Spec.Binds = []Bind{
		{Host: project, Guest: "/work/project/"}, {Host: file, Guest: "/work/file"}, {Host: parent, Guest: "/work", OwnerOnly: true},
	}
	if err := c.mountBinds(); err != nil {
		t.Fatal(err)
	}
	defer c.unmountBinds()
	w := vfs.Walker{Root: c.Root}
	for _, p := range []string{"/work/in-parent", "/work/project/in-project", "/work/file"} {
		if _, err := w.Lookup(c.Root, p, true); err != nil {
			t.Error(p, err)
		}
	}
	if c.Spec.Binds[0].Host != project {
		t.Error("the order in the spec changed")
	}
}

// TestPopulateVolume checks that an empty volume gets the files of the
// image where it is mounted, and that one with files, or nocopy, does not.
func TestPopulateVolume(t *testing.T) {
	newRoot := func() *Container {
		c := &Container{Root: vfs.NewDir(vfs.NewFS(""), 0o755)}
		data, err := c.MkdirAll("/data/sub")
		if err != nil {
			t.Fatal(err)
		}
		f, err := data.Create("f", linux.S_IFREG|0o640, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		w, err := f.Writable()
		if err != nil {
			t.Fatal(err)
		}
		w.WriteAt([]byte("deep"), 0)
		if _, err := data.Parent.Create("greeting", linux.S_IFLNK|0o777, 0, 0); err != nil {
			t.Fatal(err)
		}
		data.Parent.Child("greeting").Target = "sub/f"
		return c
	}
	// Windows makes symbolic links only with a privilege (or developer
	// mode), and keeps no Unix permission bits.
	links := true
	if dir := t.TempDir(); os.Symlink("x", filepath.Join(dir, "l")) != nil {
		links = false
	}
	filled := []string{"greeting", "sub"}
	if !links {
		filled = []string{"sub"}
	}
	empty, full, nocopy := t.TempDir(), t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(full, "mine"), []byte("x"), 0o644)
	for _, tc := range []struct {
		host     string
		populate bool
		want     []string
		filled   bool
	}{
		{empty, true, filled, true},
		{full, true, []string{"mine"}, false},
		{nocopy, false, nil, false},
	} {
		c := newRoot()
		c.Spec.Binds = []Bind{{Host: tc.host, Guest: "/data", Populate: tc.populate, OwnerOnly: true}}
		if err := c.mountBinds(); err != nil {
			t.Fatal(err)
		}
		c.unmountBinds()
		var got []string
		ents, _ := os.ReadDir(tc.host)
		for _, e := range ents {
			got = append(got, e.Name())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.host, got, tc.want)
		}
		if !tc.filled {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(tc.host, "sub", "f")); err != nil || string(b) != "deep" {
			t.Errorf("sub/f: %q, %v", b, err)
		}
		if links {
			if b, err := os.ReadFile(filepath.Join(tc.host, "greeting")); err != nil || string(b) != "deep" {
				t.Errorf("greeting, through the link: %q, %v", b, err)
			}
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(filepath.Join(tc.host, "sub", "f")); err != nil || fi.Mode().Perm() != 0o640 {
				t.Errorf("sub/f: %v, %v", fi, err)
			}
		}
	}
}
