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
	if b, err := readLayer(s, good); err != nil || string(b) != "good layer" {
		t.Fatalf("stored %q, %v", b, err)
	}
	if n, err := s.LayerSize(good); err != nil || n != int64(len("good layer")) {
		t.Fatalf("LayerSize = %d, %v", n, err)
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
	// The same in the blocks that layers are stored in.
	other := add("other layer")
	b, err := os.ReadFile(filepath.Join(out, LayerName(other)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, LayerName(bad)), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.TakeLayer(out, bad); err == nil {
		t.Error("a layer with the blocks of another was taken")
	}
	for _, name := range []string{"../x", "sha256:../../x", "md5:abc"} {
		if err := s.TakeLayer(out, name); err == nil {
			t.Errorf("%q was taken", name)
		}
	}
}

func readLayer(s *Store, diffID string) ([]byte, error) {
	f, err := s.OpenLayer(diffID)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
