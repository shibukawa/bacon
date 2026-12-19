package brewpath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStable(t *testing.T) {
	prefix := t.TempDir()
	write := func(version string) string {
		p := filepath.Join(prefix, "Cellar", "bacon-engine", version, "libexec", "bin", "bacon")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(version), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old, current := write("1.0.0"), write("1.1.0")
	if got := Stable(current); got != current {
		t.Errorf("without the link: %s", got)
	}
	if err := os.Mkdir(filepath.Join(prefix, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(prefix, "Cellar", "bacon-engine", "1.1.0"), filepath.Join(prefix, "opt", "bacon-engine")); err != nil {
		t.Skip(err) // Windows, without the right to make links
	}
	if got, want := Stable(current), filepath.Join(prefix, "opt", "bacon-engine", "libexec", "bin", "bacon"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	for _, p := range []string{
		old, // the link leads to another version
		filepath.Join(prefix, "Cellar", "bacon-engine"),
		filepath.Join(prefix, "bin", "bacon"),
	} {
		if got := Stable(p); got != p {
			t.Errorf("%s became %s", p, got)
		}
	}
}
