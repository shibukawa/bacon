package androidimg

import (
	"strings"
	"testing"
)

// TestLicenseIn finds the license of an image by its archive, as the SDK's
// repository lists them.
func TestLicenseIn(t *testing.T) {
	const repo = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<sdk:sdk-sys-img xmlns:sdk="http://schemas.android.com/sdk/android/repo/sys-img2/04">
  <license id="android-sdk-license" type="text">Terms of the SDK.
  1. Introduction</license>
  <license id="android-sdk-arm-dbt-license" type="text">Terms with the translator.</license>
  <remotePackage path="system-images;android-34;google_apis;x86_64">
    <uses-license ref="android-sdk-license"/>
    <archives><archive><complete><size>1</size><checksum type="sha1">a</checksum><url>x86_64-34_r14.zip</url></complete></archive></archives>
  </remotePackage>
  <remotePackage path="system-images;android-34;google_apis;arm64-v8a">
    <uses-license ref="android-sdk-arm-dbt-license"/>
    <archives><archive><complete><url>arm64-v8a-34_r14.zip</url></complete></archive></archives>
  </remotePackage>
</sdk:sdk-sys-img>`
	for file, want := range map[string]string{"x86_64-34_r14.zip": "android-sdk-license", "arm64-v8a-34_r14.zip": "android-sdk-arm-dbt-license"} {
		l, err := licenseIn(strings.NewReader(repo), file)
		if err != nil || l.ID != want || l.Text == "" || l.Sum() == "" {
			t.Errorf("%s: %+v, %v", file, l, err)
		}
	}
	if l, _ := licenseIn(strings.NewReader(repo), "x86_64-34_r14.zip"); !strings.HasPrefix(l.Text, "Terms of the SDK.\n") {
		t.Errorf("text %q", l.Text)
	}
	if _, err := licenseIn(strings.NewReader(repo), "x86_64-99_r01.zip"); err == nil {
		t.Error("a license for an image that is not there")
	}
}

// TestReleaseLicenses: the repository has the images of both releases.
func TestReleaseLicenses(t *testing.T) {
	if testing.Short() {
		t.Skip("downloads the SDK's repository")
	}
	for _, arch := range []string{"arm64", "amd64"} {
		r, _ := Android14(arch)
		l, err := LicenseOf(t.Context(), r.SDK)
		if err != nil {
			t.Skipf("no network? %v", err)
		}
		t.Logf("%s: %s, %d bytes", arch, l.ID, len(l.Text))
		if len(l.Text) < 1000 {
			t.Errorf("%s: license %q", arch, l.Text)
		}
	}
}
