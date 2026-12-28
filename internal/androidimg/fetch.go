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

// What android:14-arm64 is made of.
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
	URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/camera-android-14-8476a0d2e6527c63/camera-android-14-8476a0d2e6527c63-arm64.tar.gz",
	SHA256: "8f18bfbd943481c3309b132aa14e788822f5c86aaa42bba20905f723a2de37b2",
}

// IME is bacon's input method, from bacon-contrib (ime-android): the text of
// the computer's input methods and both clipboards. Java: one for both ABIs.
var IME = Download{
	URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/ime-android-14-f1e1f0aad9dbbc6b/ime-android-14-f1e1f0aad9dbbc6b.tar.gz",
	SHA256: "19ecab391235632010609f103da16737ab06b4c6edb483fbfa70409cccd65219",
}

// Release is what an image of an Android for an ABI is made of: the same for
// arm64 and x86_64, each of bacon-contrib's builds for the ABI.
type Release struct {
	Version    int    // Android's: 14, 17
	API        int    // the SDK's level: 34 (Android 14), 37 (Android 17)
	ABI        string // arm64-v8a, x86_64
	Arch       string // the image's: arm64, amd64
	SDK        Download
	Cuttlefish *Download // nil: the SDK's vendor
	Venus      *Download
	Codec2     *Download
	Camera     *Download
	Vulkan     *Download // SwiftShader, for containers without the GPU (the SDK's vendor has none)
	IME        *Download // bacon's input method
}

// Tag is how the images of the release are named: android:VERSION-TAG.
func (r Release) Tag() string {
	if r.ABI == "x86_64" {
		return "x86_64"
	}
	return "arm64"
}

// Name is the image's: android:17-x86_64.
func (r Release) Name() string { return fmt.Sprintf("android:%d-%s", r.Version, r.Tag()) }

// Short is the image's other name, on the host's processor: android:17.
func (r Release) Short() string { return fmt.Sprintf("android:%d", r.Version) }

// Versions are the releases there are, by Android's version, the default
// first.
var Versions = []int{17, 14}

// apis are the SDK's levels of the versions.
var apis = map[int]int{14: 34, 17: 37}

// VersionOf is the version of Android that n names: a version (14, 17) or
// the SDK's level of one (34, 37); 0 for none.
func VersionOf(n int) int {
	for v, api := range apis {
		if n == v || n == api {
			return v
		}
	}
	return 0
}

// ReleaseOf is the release of Android version (14, 17; or the SDK's level,
// 34, 37) for the host's processor (GOARCH): arm64 or amd64.
func ReleaseOf(version int, goarch string) (Release, error) {
	v := VersionOf(version)
	if v == 0 {
		return Release{}, fmt.Errorf("no image of Android %d (there are 14 and 17)", version)
	}
	r, err := releaseOf(apis[v], goarch)
	r.Version = v
	return r, err
}

func releaseOf(api int, goarch string) (Release, error) {
	switch {
	case api == 34 && goarch == "arm64":
		return Release{API: 34, ABI: "arm64-v8a", Arch: "arm64", SDK: SDK34, Cuttlefish: &Cuttlefish14, Venus: &Venus, Codec2: &Codec2, Camera: &Camera, IME: &IME}, nil
	case api == 34 && goarch == "amd64":
		return Release{API: 34, ABI: "x86_64", Arch: "amd64", SDK: SDK34x86, Cuttlefish: &Cuttlefish14x86, Venus: &VenusX86, Codec2: &Codec2X86, Camera: &CameraX86, IME: &IME}, nil
	case api == 37 && goarch == "amd64":
		// The SDK's image alone: its vendor runs graphics in the guest
		// (minigbm, the composer on DRM, the system's ANGLE). bacon-contrib's
		// HALs are Android 14's: not yet.
		return Release{API: 37, ABI: "x86_64", Arch: "amd64", SDK: SDK37x86, Venus: &VenusX86, Codec2: &Codec2v17x86, Camera: &Camera17x86, Vulkan: &SwiftShaderX86, IME: &IME}, nil
	case api == 37 && goarch == "arm64":
		return Release{API: 37, ABI: "arm64-v8a", Arch: "arm64", SDK: SDK37, Venus: &Venus, Codec2: &Codec2v17, Camera: &Camera17, Vulkan: &SwiftShader, IME: &IME}, nil
	}
	return Release{}, fmt.Errorf("no image of Android for the SDK's level %d", api)
}

// Android14 is the release of Android 14 for goarch.
func Android14(goarch string) (Release, error) { return ReleaseOf(14, goarch) }

// What android:17-x86_64 is made of: the SDK's Android 17 image with
// Google APIs, vendor too (64-bit only).
// bacon's Codec2 HAL for Android 17: an AIDL service (IComponentStore/default1).
var (
	Codec2v17 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/codec2-android-17-1708fd7f4af34767/codec2-android-17-1708fd7f4af34767-arm64.tar.gz",
		SHA256: "16399fbdb8c1a5028c9c611f0442717b8cd30e44d09168468516e8b7b0e46994",
	}
	Codec2v17x86 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/codec2-android-17-1708fd7f4af34767/codec2-android-17-1708fd7f4af34767-x86_64.tar.gz",
		SHA256: "fe8a81228cb5ec9f876285c028e23ba84dcb1dfff14c3ccc7c324027d1b84745",
	}
)

// bacon's camera HAL for Android 17 (AOSP 17's external camera provider).
var (
	Camera17 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/camera-android-17-1b9f0b68b9107dfa/camera-android-17-1b9f0b68b9107dfa-arm64.tar.gz",
		SHA256: "1ac3d21aa2b07750d6af3baa6c571171cd3b7b0f111d06e3ab9909710289542b",
	}
	Camera17x86 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/camera-android-17-1b9f0b68b9107dfa/camera-android-17-1b9f0b68b9107dfa-x86_64.tar.gz",
		SHA256: "187f1cd47714a13a27350b666a415c65a9fe5fae1672c24be5dd730b33c2ab8a",
	}
)

// SwiftShader, Vulkan on the CPU (vulkan.pastel.so), from bacon-contrib
// (swiftshader-android): what ANGLE draws with without the GPU, as the
// SDK's vendor has none of its own (the emulator's is its host's).
var (
	SwiftShader = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/swiftshader-android-2026.12.17-88bf611b817777ab/swiftshader-android-2026.12.17-88bf611b817777ab-arm64.tar.gz",
		SHA256: "af956ce9ac202623ed13d728a221235278f8300de5e7e70641d60e4223a2854c",
	}
	SwiftShaderX86 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/swiftshader-android-2026.12.17-88bf611b817777ab/swiftshader-android-2026.12.17-88bf611b817777ab-x86_64.tar.gz",
		SHA256: "1e61366473f9168114394bb7b999ecc35a0eb56e674c5ec4997fd29021c8e929",
	}
)

var SDK37 = Download{
	URL:    "https://dl.google.com/android/repository/sys-img/google_apis/arm64-v8a-37.0_r08.zip",
	SHA256: "a805271ba138841e1b960c0ffca3c54d4fd1165262db7a3c390063c08fbe61fc",
}

var SDK37x86 = Download{
	URL:    "https://dl.google.com/android/repository/sys-img/google_apis/x86_64-37.0_r08.zip",
	SHA256: "75ed072b88f9bb7edde0e3d22427deddbdad8be168b058a79269b55de40f6f25",
}

// The same builds for x86_64 (Linux hosts with KVM).
var (
	SDK34x86 = Download{
		URL:    "https://dl.google.com/android/repository/sys-img/google_apis/x86_64-34_r14.zip",
		SHA256: "783a40134baf4f3012d4464fbe1571b1612a0dbd2e7a44d14bd8328923443833",
	}
	Cuttlefish14x86 = Download{
		URL:    "https://ci.android.com/builds/submitted/17174556/aosp_cf_x86_64_phone-userdebug/latest/raw/aosp_cf_x86_64_phone-img-17174556.zip",
		SHA256: "69fe39e8c791fff4820c90f535822c50416c64dd008a60276a55497d13605537",
	}
	// bacon's Codec2 HAL and camera HAL for x86_64: video on the host's
	// hardware (hwmediacodec, VA-API on Linux), the host's cameras.
	Codec2X86 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/codec2-android-14-35f0b0d0a677f037/codec2-android-14-35f0b0d0a677f037-x86_64.tar.gz",
		SHA256: "82fa6aa544b126989bfdb886be82d3e6240107e080fc799a90308de5a7e8085e",
	}
	CameraX86 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/camera-android-14-f011baf44055b2e9/camera-android-14-f011baf44055b2e9-x86_64.tar.gz",
		SHA256: "11ddac1a45a4fd54232631b8cad6d28807db2311533097b3f5522e711d9c20bb",
	}
	// Venus for x86_64: Android draws on the host's GPU with --gpus.
	VenusX86 = Download{
		URL:    "https://github.com/shibukawa/bacon-contrib/releases/download/mesa-android-26.3.3-d5382544707e08d6/mesa-android-26.3.3-d5382544707e08d6-x86_64.tar.gz",
		SHA256: "a94e73529fdc24ef427813d028d2ec44061e06cb95aa0c33e63fb8be0ef167d7",
	}
)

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
		// <package>/bin/hw/..., <package>/etc/..., <package>/lib64/...,
		// <package>/app/...; not the licenses
		_, rel, ok := strings.Cut(h.Name, "/")
		if !ok || !(strings.HasPrefix(rel, "bin/") || strings.HasPrefix(rel, "etc/") || strings.HasPrefix(rel, "lib64/") || strings.HasPrefix(rel, "app/")) {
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

// StaleDownloads are the files in dir (where Fetch puts them) that no
// release of either processor needs any more: bacon-contrib's HALs that were
// pinned before, partial downloads. The SDK's and Cuttlefish's images of
// both stay, so that a pull for the other processor does not fetch them
// again.
func StaleDownloads(dir string) []string {
	keep := map[string]bool{}
	for _, v := range Versions {
		for _, arch := range []string{"arm64", "amd64"} {
			rel, err := ReleaseOf(v, arch)
			if err != nil {
				continue
			}
			for _, d := range []*Download{&rel.SDK, rel.Cuttlefish, rel.Venus, rel.Codec2, rel.Camera, rel.Vulkan, rel.IME} {
				if d != nil {
					keep[d.File()] = true
					keep[d.File()+".sha256"] = true
				}
			}
		}
	}
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if !e.IsDir() && !keep[e.Name()] {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}
