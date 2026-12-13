//go:build windows

package container

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shibukawa/tct/internal/vfs"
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
