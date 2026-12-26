package androidimg

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStaleDownloads(t *testing.T) {
	dir := t.TempDir()
	keep := []string{SDK34.File(), SDK34.File() + ".sha256", Camera.File(), Cuttlefish14x86.File()}
	stale := []string{"camera-android-14-0000000000000000-arm64.tar.gz", "camera-android-14-0000000000000000-arm64.tar.gz.sha256", SDK34.File() + ".part"}
	for _, f := range append(slices.Clone(keep), stale...) {
		os.WriteFile(filepath.Join(dir, f), nil, 0o644)
	}
	os.Mkdir(filepath.Join(dir, "a-directory"), 0o755)
	var got []string
	for _, p := range StaleDownloads(dir) {
		got = append(got, filepath.Base(p))
	}
	slices.Sort(got)
	slices.Sort(stale)
	if !slices.Equal(got, stale) {
		t.Errorf("stale %v, want %v", got, stale)
	}
}
