package procname

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForImage(t *testing.T) {
	hash := strings.Repeat("0a", 32)
	for _, c := range []struct {
		ref   string
		names []string
		want  string
	}{
		{"nginx", []string{"docker.io/library/nginx:latest"}, "nginx"},
		{"nginx:alpine", []string{"docker.io/library/nginx:alpine"}, "nginx"},
		{"localhost:5000/team/my-app_x.y:1", []string{"localhost:5000/team/my-app_x.y:1"}, "my-app_x.y"},
		{"sha256:0b68d5fc1c2e", []string{"docker.io/library/redis:alpine"}, "redis"},
		{"0b68d5fc1c2e", nil, "image"},
		{"mcr.microsoft.com/devcontainers/base:debian", []string{"mcr.microsoft.com/devcontainers/base:debian"}, "devcontainer--base"},
		{"vsc-my-app-" + hash + "-features-uid", []string{"docker.io/library/vsc-my-app-" + hash + "-features-uid:latest"}, "devcontainer--my-app"},
		{"vsc-tool", []string{"docker.io/library/vsc-tool:latest"}, "vsc-tool"},
		{"x", []string{`evil/..\..\a b"&c`}, ".._.._a_b__c"},
	} {
		if got := clean(ForImage(c.ref, c.names)); got != c.want {
			t.Errorf("ForImage(%q, %q) = %q, want %q", c.ref, c.names, got, c.want)
		}
	}
}

func TestEnsureExe(t *testing.T) {
	root := t.TempDir()
	self := filepath.Join(root, "bacon.exe")
	write := func(s string) {
		t.Helper()
		os.Remove(self)
		if err := os.WriteFile(self, []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ensure := func(name string) string {
		t.Helper()
		p, err := ensureExe(root, self, name, "")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("v1")
	a := ensure("a@container.exe")
	fi, _ := os.Stat(self)
	li, _ := os.Stat(a)
	if !os.SameFile(fi, li) {
		t.Error("not a hard link")
	}
	if again := ensure("a@container.exe"); again != a {
		t.Errorf("path changed: %s, %s", a, again)
	}
	write("version 2")
	b := ensure("a@container.exe")
	if got, _ := os.ReadFile(b); string(got) != "version 2" {
		t.Errorf("new build runs %q", got)
	}
	if _, err := os.Stat(a); err == nil {
		t.Error("link of the old build is still there")
	}
	// The fallback for another volume must be accepted on the next start.
	os.Remove(b)
	fi, _ = os.Stat(self)
	if err := copyExe(self, b, fi); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(b)
	ensure("a@container.exe")
	after, _ := os.Stat(b)
	if !os.SameFile(before, after) {
		t.Error("copy was not reused")
	}
}

// StableExe keeps its path across builds: the directory of the version, not
// of the build, which Exe's own leave alone.
func TestStableExe(t *testing.T) {
	root := t.TempDir()
	p1, err := StableExe(root, "android", "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "bin", "v1.2.3"); filepath.Dir(p1) != want {
		t.Errorf("%s, not in %s", p1, want)
	}
	if _, err := Exe(root, "other"); err != nil {
		t.Fatal(err)
	}
	p2, err := StableExe(root, "android", "1.2.3")
	if err != nil || p2 != p1 {
		t.Errorf("%s, %v; first %s", p2, err, p1)
	}
	if _, err := os.Stat(p1); err != nil {
		t.Errorf("Exe removed it: %v", err)
	}
}
