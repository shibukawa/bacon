//go:build !windows

package dockercli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLink(t *testing.T) {
	root := t.TempDir()
	cmd := filepath.Join(root, "docker-cli", "bacon-docker")
	os.MkdirAll(filepath.Dir(cmd), 0o755)
	os.WriteFile(cmd, []byte("program"), 0o755)
	bin := filepath.Join(root, "bin")
	other := filepath.Join(root, "other")
	os.MkdirAll(other, 0o755)
	l := &Link{Command: cmd, Dir: bin}
	t.Setenv("PATH", bin)
	if st := l.Status(); st.Made || st.First != "" || st.Path != filepath.Join(bin, "docker") {
		t.Errorf("before: %+v", st)
	}
	for range 2 {
		if err := l.Make(); err != nil {
			t.Fatal(err)
		}
	}
	if st := l.Status(); !st.Made || !st.OnPath || st.First != "" {
		t.Errorf("made: %+v", st)
	}
	os.WriteFile(filepath.Join(other, "docker"), []byte("other"), 0o755)
	t.Setenv("PATH", other+string(os.PathListSeparator)+bin)
	if st := l.Status(); !st.Made || !st.OnPath || st.First != filepath.Join(other, "docker") {
		t.Errorf("behind another: %+v", st)
	}
	t.Setenv("PATH", other)
	if st := l.Status(); !st.Made || st.OnPath {
		t.Errorf("not on PATH: %+v", st)
	}
	if err := l.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(bin, "docker")); err == nil {
		t.Error("the link is still there")
	}
	if err := l.Remove(); err != nil {
		t.Error("removing twice:", err)
	}

	// A docker that tct did not make stays.
	l.Dir = other
	if err := l.Make(); err == nil {
		t.Error("another docker was replaced")
	}
	if err := l.Remove(); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(filepath.Join(other, "docker")); string(b) != "other" {
		t.Error("another docker was removed")
	}
}
