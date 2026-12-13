package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestCloneDir copies a writable layer as a whole where the OS can, and
// leaves the copy independent of the original.
func TestCloneDir(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	want := map[string][]byte{}
	for i := range 50 {
		b := bytes.Repeat([]byte{byte(i)}, i*1000) // f0 is empty
		if i == 7 {
			b = bytes.Repeat([]byte("big"), 1<<20)
		}
		name := fmt.Sprintf("f%d", i)
		want[name] = b
		if err := os.WriteFile(filepath.Join(src, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	err := cloneDir(src, dst)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("cloneDir is not done on this OS")
	}
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range want {
		got, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, b) {
			t.Fatalf("%s: %d bytes, want %d", name, len(got), len(b))
		}
	}
	if err := os.WriteFile(filepath.Join(dst, "f7"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(src, "f7")); !bytes.Equal(got, want["f7"]) {
		t.Fatal("writing the copy changed the original")
	}
}

// TestCloneDirOnlyFiles refuses directories it does not expect, copying
// nothing (the caller then copies file by file).
func TestCloneDirOnlyFiles(t *testing.T) {
	if errors.Is(cloneDir(t.TempDir(), t.TempDir()), errors.ErrUnsupported) {
		t.Skip("cloneDir is not done on this OS")
	}
	src, dst := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(src, "f1"), []byte("x"), 0o644)
	os.Mkdir(filepath.Join(src, "sub"), 0o755)
	err := cloneDir(src, dst)
	if errors.Is(err, errors.ErrUnsupported) {
		if ents, _ := os.ReadDir(dst); len(ents) != 0 {
			t.Fatalf("copied %d entries before refusing", len(ents))
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	// An OS that clones whole trees (macOS) copies the subdirectory too.
	if _, err := os.Stat(filepath.Join(dst, "sub")); err != nil {
		t.Fatal(err)
	}
}
