//go:build !windows

package alias

import (
	"os"
	"path/filepath"
	"testing"
)

func TestName(t *testing.T) {
	root := t.TempDir()
	bacon := filepath.Join(root, "bacon", "bin", "bacon")
	os.MkdirAll(filepath.Dir(bacon), 0o755)
	os.WriteFile(bacon, []byte("program"), 0o755)
	bin := filepath.Join(root, "bin")
	other := filepath.Join(root, "other")
	os.MkdirAll(other, 0o755)
	n := &Name{Target: bacon, Dir: bin}
	t.Setenv("PATH", bin)
	if st := n.Status(); st.Made || st.First != "" || st.Path != filepath.Join(bin, "docker") {
		t.Errorf("before: %+v", st)
	}
	for range 2 { // twice is the same as once
		if err := n.Make(); err != nil {
			t.Fatal(err)
		}
	}
	if st := n.Status(); !st.Made || !st.OnPath || st.First != "" {
		t.Errorf("made: %+v", st)
	}
	if to, _ := os.Readlink(filepath.Join(bin, "docker")); to != bacon {
		t.Errorf("docker leads to %q", to)
	}
	os.WriteFile(filepath.Join(other, "docker"), []byte("other"), 0o755)
	t.Setenv("PATH", other+string(os.PathListSeparator)+bin)
	if st := n.Status(); !st.Made || !st.OnPath || st.First != filepath.Join(other, "docker") {
		t.Errorf("behind another: %+v", st)
	}
	t.Setenv("PATH", other)
	if st := n.Status(); !st.Made || st.OnPath {
		t.Errorf("not on PATH: %+v", st)
	}
	if target, ok := Forward(filepath.Join(bin, "docker")); ok {
		t.Errorf("forwards to %q; the link is bacon itself", target)
	}
	for range 2 {
		if err := n.Remove(); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := os.ReadDir(bin); len(left) != 0 {
		t.Error("left in the directory:", left)
	}
	if _, err := os.Stat(bacon); err != nil {
		t.Error("bacon went with the name")
	}

	// Programs that bacon did not put there stay.
	n.Dir = other
	if err := n.Make(); err == nil {
		t.Error("another docker was replaced")
	}
	if err := n.Remove(); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(filepath.Join(other, "docker")); string(b) != "other" {
		t.Error("another docker was removed")
	}
}
