package vfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shibukawa/bacon/internal/linux"
)

func TestReadOnlyHostDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a")
	os.WriteFile(file, []byte("keep"), 0o644)
	os.Mkdir(filepath.Join(dir, "d"), 0o755)
	root, err := NewHostDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	root.FS.ReadOnly = true
	check := func(op string, err error) {
		if err != linux.EROFS {
			t.Errorf("%s: %v, want EROFS", op, err)
		}
	}
	_, err = root.Child("a").Writable()
	check("write", err)
	_, err = root.Create("b", linux.S_IFREG|0o644, 0, 0)
	check("create", err)
	_, err = root.Child("d").Create("b", linux.S_IFDIR|0o755, 0, 0)
	check("mkdir", err)
	check("unlink", root.Unlink("a"))
	check("rmdir", root.Rmdir("d"))
	check("rename", Rename(root, "a", root, "c"))
	if b, _ := os.ReadFile(file); string(b) != "keep" {
		t.Errorf("host file changed: %q", b)
	}
}
