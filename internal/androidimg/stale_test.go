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

// The images with Google Play have the file names of those with Google
// APIs in another directory: they are kept apart, and both stay.
func TestPlayDownloads(t *testing.T) {
	for _, arch := range []string{"arm64", "amd64"} {
		apis, err := ReleaseOf(17, arch)
		if err != nil {
			t.Fatal(err)
		}
		play, err := PlayReleaseOf(17, arch)
		if err != nil {
			t.Fatal(err)
		}
		if !play.Play || play.SDK.File() == apis.SDK.File() || play.Name() != "android:17-play-"+apis.Tag() || play.Short() != "android:17-play" {
			t.Errorf("%s: %s (%s), %s", arch, play.SDK.File(), play.Name(), apis.SDK.File())
		}
		if repositoryOf(play.SDK) != "https://dl.google.com/android/repository/sys-img/google_apis_playstore/sys-img2-4.xml" || repositoryOf(apis.SDK) != SDKRepository {
			t.Errorf("%s: repositories %s, %s", arch, repositoryOf(play.SDK), repositoryOf(apis.SDK))
		}
		dir := t.TempDir()
		for _, f := range []string{play.SDK.File(), apis.SDK.File()} {
			os.WriteFile(filepath.Join(dir, f), nil, 0o644)
		}
		if stale := StaleDownloads(dir); len(stale) != 0 {
			t.Errorf("%s: stale %v", arch, stale)
		}
	}
	if _, err := PlayReleaseOf(14, "arm64"); err == nil {
		t.Error("Android 14 with Google Play")
	}
}
