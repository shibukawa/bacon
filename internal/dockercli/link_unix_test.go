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
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(bin, name))
		return string(b)
	}
	if st := l.Status(); st.Made || st.First != "" || st.Path != filepath.Join(bin, "docker") {
		t.Errorf("before: %+v", st)
	}

	// Installing: bacon-docker is found, and nothing is called docker.
	for range 2 {
		if err := l.Publish(); err != nil {
			t.Fatal(err)
		}
	}
	if read("bacon-docker") != "program" || read("docker") != "" {
		t.Error("after installing: bacon-docker", read("bacon-docker"), "docker", read("docker"))
	}
	if st := l.Status(); st.Made || !st.OnPath {
		t.Errorf("published: %+v", st)
	}

	// The name: on and off change nothing else.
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
	for range 2 {
		if err := l.Remove(); err != nil {
			t.Fatal(err)
		}
	}
	if read("docker") != "" || read("bacon-docker") != "program" {
		t.Error("after removing the name: docker", read("docker"), "bacon-docker", read("bacon-docker"))
	}
	for range 2 {
		if err := l.Unpublish(); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := os.ReadDir(bin); len(left) != 0 {
		t.Error("left in the directory:", left)
	}

	// Programs that bacon did not put there stay.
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
