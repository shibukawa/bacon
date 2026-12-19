package image

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestTakeLayer: a layer that a confined build step wrote goes into the
// store only with the contents that its name says, and only by its name.
func TestTakeLayer(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	add := func(text string) string {
		t.Helper()
		id, err := AddLayerIn(out, func(w io.Writer) error { _, err := io.WriteString(w, text); return err })
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	good := add("good layer")
	if err := s.TakeLayer(out, good); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(s.LayerPath(good)); err != nil || string(b) != "good layer" {
		t.Fatalf("stored %q, %v", b, err)
	}
	bad := add("bad layer")
	if err := os.WriteFile(filepath.Join(out, LayerName(bad)), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.TakeLayer(out, bad); err == nil {
		t.Error("a layer whose contents changed was taken")
	}
	if _, err := os.Stat(s.LayerPath(bad)); err == nil {
		t.Error("it is in the store")
	}
	for _, name := range []string{"../x", "sha256:../../x", "md5:abc"} {
		if err := s.TakeLayer(out, name); err == nil {
			t.Errorf("%q was taken", name)
		}
	}
}
