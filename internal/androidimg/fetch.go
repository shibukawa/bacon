package androidimg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Download is a file that an image is made from, by its SHA-256.
type Download struct {
	URL, SHA256 string
}

// File is its name in the download directory.
func (d Download) File() string { return filepath.Base(strings.SplitN(d.URL, "?", 2)[0]) }

// What android:34-hybrid-arm64 is made of.
var (
	// The SDK's Android 14 system image with Google APIs, for arm64 (the
	// Android SDK's license: each user downloads it from Google).
	SDK34 = Download{
		URL:    "https://dl.google.com/android/repository/sys-img/google_apis/arm64-v8a-34_r14.zip",
		SHA256: "bd1c323cbdd3c9dd55dde54588b298d172fd126fe16e127a7bd7aeab6897890a",
	}
	// Cuttlefish's Android 14 phone build of AOSP's CI (aosp-android14-gsi,
	// aosp_cf_arm64_phone-userdebug), whose vendor runs graphics in the guest.
	Cuttlefish14 = Download{
		URL:    "https://ci.android.com/builds/submitted/17174556/aosp_cf_arm64_phone-userdebug/latest/raw/aosp_cf_arm64_phone-img-17174556.zip",
		SHA256: "5062edb0356332e48bc025d418c5544eb941d65fa2d22882678db165a42247ad",
	}
	// Mesa's Venus for Android, from bacon-contrib (mesa-android).
	Venus = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/mesa-android-26.3.3-9cb7e84710075d48/mesa-android-26.3.3-9cb7e84710075d48-arm64.tar.gz",
		SHA256: "72946e33432c7c2f7800a82f2705f5614859683c8bc98e5c07f2956fa69bbd10",
	}
)

// Codec2 is bacon's Codec2 HAL, from bacon-contrib (codec2-android): codecs
// that bacon runs on the host's hardware (c2.bacon.{av1,avc,hevc}.decoder,
// c2.bacon.{avc,hevc}.encoder).
var Codec2 = Download{
	URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/codec2-android-14-b9f6068442630ff1/codec2-android-14-b9f6068442630ff1-arm64.tar.gz",
	SHA256: "eb3002a2778cb8918e3861c73cc48dfae3cc503f377ffb32c19435309c537c7f",
}

// Camera is bacon's camera HAL, from bacon-contrib (camera-android): AOSP's
// external camera provider, on the host's cameras that bacon serves as
// /dev/videoN.
var Camera = Download{
	URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/camera-android-14-dccabaeba571a7bb/camera-android-14-dccabaeba571a7bb-arm64.tar.gz",
	SHA256: "cccee3dade1773b6c2a9109aad4e63c3dd086ca5f09daf9eb1cfe0a3dc03d27f",
}

// VendorFiles are the files of a release of bacon-contrib's HALs in file,
// by their paths in the vendor partition (bin/hw/..., etc/...).
func VendorFiles(file string) (map[string][]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		// <package>/bin/hw/..., <package>/etc/...; not the licenses
		_, rel, ok := strings.Cut(h.Name, "/")
		if !ok || !(strings.HasPrefix(rel, "bin/") || strings.HasPrefix(rel, "etc/")) {
			continue
		}
		var b bytes.Buffer
		if _, err := io.Copy(&b, tr); err != nil {
			return nil, err
		}
		files[rel] = b.Bytes()
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s: no files of the vendor partition", file)
	}
	return files, nil
}

// Fetch downloads d into dir, unless a file with its digest is there, and
// returns its path. A partial download is started again.
func Fetch(ctx context.Context, dir string, d Download, progress func(name string, done, total int64)) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	out := filepath.Join(dir, d.File())
	if ok, _ := hasDigest(out, d.SHA256); ok {
		return out, nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", d.URL, nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("%s: %s", d.URL, res.Status)
	}
	tmp := out + ".part"
	w, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	var done int64
	buf := make([]byte, 1<<20)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				w.Close()
				return "", werr
			}
			h.Write(buf[:n])
			done += int64(n)
			if progress != nil {
				progress(d.File(), done, res.ContentLength)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			w.Close()
			return "", fmt.Errorf("%s: %w", d.URL, err)
		}
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != d.SHA256 {
		os.Remove(tmp)
		return "", fmt.Errorf("%s: SHA-256 %s, want %s", d.URL, got, d.SHA256)
	}
	if err := os.Rename(tmp, out); err != nil {
		return "", err
	}
	os.WriteFile(out+".sha256", []byte(d.SHA256+"\n"), 0o644)
	return out, nil
}

// hasDigest tells whether the file at path has the digest want. Once it was
// checked, path.sha256 says so (unless the file changed after it).
func hasDigest(path, want string) (bool, error) {
	mark := path + ".sha256"
	if b, err := os.ReadFile(mark); err == nil && strings.TrimSpace(string(b)) == want {
		fi, err1 := os.Stat(path)
		mi, err2 := os.Stat(mark)
		if err1 == nil && err2 == nil && !fi.ModTime().After(mi.ModTime()) {
			return true, nil
		}
	}
	ok, err := digestIs(path, want)
	if ok {
		os.WriteFile(mark, []byte(want+"\n"), 0o644)
	}
	return ok, err
}

func digestIs(path, want string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == want, nil
}

// VenusLibrary is hw/vulkan.virtio.so of the release in file.
func VenusLibrary(file string) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s: no hw/vulkan.virtio.so", file)
		}
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(h.Name, "/hw/vulkan.virtio.so") {
			var b bytes.Buffer
			if _, err := io.Copy(&b, tr); err != nil {
				return nil, err
			}
			return b.Bytes(), nil
		}
	}
}
