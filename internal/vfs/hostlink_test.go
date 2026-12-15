package vfs

import (
	"os"
	"path/filepath"
	"testing"
)

// A bind mount of a symbolic link mounts what it points to, as with /tmp on
// macOS, which is a link to private/tmp.
func TestHostDirThroughLink(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "private", "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "private", "tmp", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "tmp")
	if err := os.Symlink(filepath.Join("private", "tmp"), link); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	root, err := NewHostDir(link)
	if err != nil {
		t.Fatal(err)
	}
	if !root.IsDir() {
		t.Fatalf("mode %o, want a directory", root.Mode)
	}
	if root.Child("f") == nil {
		t.Fatal("f is missing in the mounted directory")
	}
	// And a link to a file is the file.
	flink := filepath.Join(base, "flink")
	if err := os.Symlink(filepath.Join("private", "tmp", "f"), flink); err != nil {
		t.Fatal(err)
	}
	if got, want := Resolve(flink), Resolve(filepath.Join(base, "private", "tmp", "f")); got != want {
		t.Fatalf("Resolve = %s, want %s", got, want)
	}
}
