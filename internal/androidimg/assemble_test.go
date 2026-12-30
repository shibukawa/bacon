package androidimg

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditCodecs(t *testing.T) {
	in := `<Decoders>
        <MediaCodec name="c2.goldfish.h264.decoder" type="video/avc">
            <Limit name="size" min="96x96" max="4096x4096" />
        </MediaCodec>
        <MediaCodec name="c2.goldfish.vp9.decoder" type="video/x-vnd.on2.vp9">
            <Limit name="size" min="96x96" max="4096x4096" />
        </MediaCodec>
        <MediaCodec name="OMX.android.goldfish.h264.decoder" type="video/avc" />
    </Decoders>`
	out := editCodecs("media_codecs_google_video.xml", in)
	if strings.Contains(out, "vp9") || strings.Contains(out, "OMX.") {
		t.Errorf("dropped codecs stay:\n%s", out)
	}
	h264 := strings.Index(out, `c2.goldfish.h264.decoder`)
	hevc := strings.Index(out, `c2.goldfish.hevc.decoder`)
	if h264 < 0 || hevc < h264 || !strings.Contains(out[hevc:], "</Decoders>") {
		t.Errorf("HEVC is not after H.264 among the decoders:\n%s", out)
	}
	if again := editCodecs("media_codecs_google_video.xml", out); again != out {
		t.Error("a second edit changes it again")
	}
	if m := editCodecs("media_codecs.xml", in); strings.Contains(m, "hevc") {
		t.Error("HEVC added to media_codecs.xml")
	}
}

func TestBootconfig(t *testing.T) {
	b := string(Bootconfig([]byte("androidboot.slot_suffix=_a\x00androidboot.fstab_suffix=cf\x00androidboot.hardware=cutf_cvm\x00\x00")))
	if strings.Contains(b, "slot_suffix") || strings.Contains(b, "fstab_suffix=cf") {
		t.Errorf("slots or Cuttlefish's fstab stay:\n%s", b)
	}
	for _, w := range []string{"androidboot.hardware=cutf_cvm\n", "androidboot.fstab_suffix=bacon\n", "androidboot.hardware.gralloc=minigbm\n"} {
		if !strings.Contains(b, w) {
			t.Errorf("no %q in\n%s", w, b)
		}
	}
}

func TestAPEXManifest(t *testing.T) {
	// name "com.android.art" (field 1), version 341311000 (field 2), and a
	// field that is skipped (3, a string).
	b := []byte{0x0a, 15}
	b = append(b, "com.android.art"...)
	b = append(b, 0x10)
	b = binary.AppendUvarint(b, 341311000)
	b = append(b, 0x1a, 2, 'x', 'y')
	name, ver, err := apexManifest(b)
	if err != nil || name != "com.android.art" || ver != 341311000 {
		t.Fatalf("%q %d %v", name, ver, err)
	}
	if _, _, err := apexManifest([]byte{0x0a, 50, 'a'}); err == nil {
		t.Fatal("a field beyond the end was taken")
	}
}

func TestPatchMinigbm(t *testing.T) {
	b := make([]byte, 0x13000)
	binary.LittleEndian.PutUint32(b[0x12E24:], 0x528AC9D4)
	for _, p := range minigbmPatches {
		old, _ := hex.DecodeString(p.old)
		copy(b[p.off:], old)
	}
	out, said, err := patchMinigbm(b)
	if err != nil || len(said) != len(minigbmPatches) {
		t.Fatal(said, err)
	}
	for _, p := range minigbmPatches {
		nw, _ := hex.DecodeString(p.new)
		if string(out[p.off:p.off+len(nw)]) != string(nw) {
			t.Errorf("%s: not patched", p.what)
		}
	}
	if _, said, err := patchMinigbm(out); err != nil || !strings.Contains(said[0], "already") {
		t.Errorf("twice: %v %v", said, err)
	}
	other := make([]byte, 0x13000)
	if got, said, err := patchMinigbm(other); err != nil || &got[0] != &other[0] || !strings.Contains(said[0], "left alone") {
		t.Errorf("another library: %v %v", said, err)
	}
}

// x86_64's library: NV12's call before NV21's gets SCANOUT, once.
func TestPatchMinigbmX86(t *testing.T) {
	b := make([]byte, 0x2000)
	copy(b[0x1000:], minigbmNV12x86)
	copy(b[0x1000+len(minigbmNV12x86)+10:], minigbmNV21x86)
	copy(b[0x1800:], minigbmNV12x86) // the same instructions with no NV21 after
	out, said, err := patchMinigbm(b)
	if err != nil || len(said) != 1 || out[0x1001] != 0xc1 || out[0x1801] != 0xc0 || b[0x1001] != 0xc0 {
		t.Fatalf("%v %v: %#x %#x", said, err, out[0x1001], out[0x1801])
	}
	if _, said, err := patchMinigbm(out); err != nil || !strings.Contains(said[0], "already") {
		t.Errorf("twice: %v %v", said, err)
	}
}

func TestEditPropsX86(t *testing.T) {
	tr := newTree()
	tr.write("system/build.prop", nil)
	tr.write("vendor/build.prop", []byte("ro.vendor.product.cpu.abilist=x86_64,x86\nro.vendor.product.cpu.abilist32=x86\n"))
	if err := editProps(tr, "x86_64", true); err != nil {
		t.Fatal(err)
	}
	if v, _ := tr.read("vendor/build.prop"); !strings.HasPrefix(string(v), "ro.vendor.product.cpu.abilist=x86_64\n") || strings.Contains(string(v), "abilist32") {
		t.Errorf("vendor/build.prop: %q", v)
	}
}

func TestEditProps(t *testing.T) {
	tr := newTree()
	tr.write("system/build.prop", []byte("ro.system.build.fingerprint=google/sdk/emu:14\n"))
	tr.write("vendor/build.prop", []byte("ro.apex.updatable=true\nro.vendor.product.cpu.abilist=arm64-v8a,armeabi-v7a\nro.vendor.product.cpu.abilist32=armeabi-v7a\nro.zygote=zygote64_32\nro.vendor.build.fingerprint=cf/aosp/vsoc:14"))
	tr.write("product/etc/build.prop", []byte("ro.product.x=1\n"))
	if err := editProps(tr, "arm64-v8a", true); err != nil {
		t.Fatal(err)
	}
	v, _ := tr.read("vendor/build.prop")
	want := "ro.apex.updatable=false\nro.vendor.product.cpu.abilist=arm64-v8a\nro.zygote=zygote64\nro.vendor.build.fingerprint=google/sdk/emu:14\ndalvik.vm.dex2oat64.enabled=true\n"
	if string(v) != want {
		t.Errorf("vendor/build.prop:\n%q\nwant\n%q", v, want)
	}
	if p, _ := tr.read("product/etc/build.prop"); !strings.Contains(string(p), "persist.zygote.app_data_isolation=false\n") {
		t.Errorf("product/etc/build.prop: %q", p)
	}
}

func TestTreeExists(t *testing.T) {
	tr := newTree()
	tr.m[""] = &entry{mode: fs.ModeDir | 0o755}
	tr.m["system"] = &entry{mode: fs.ModeDir | 0o755}
	tr.m["system/lib64"] = &entry{mode: fs.ModeDir | 0o755}
	tr.write("system/lib64/libc.so", nil)
	tr.symlink("lib", "system/lib64")
	tr.symlink("abs", "/system/lib64/libc.so")
	tr.symlink("loop", "loop")
	for p, want := range map[string]bool{"lib/libc.so": true, "abs": true, "lib/none": false, "loop": false, "system/lib64": true} {
		if got := tr.exists(p); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
}

func TestAddCodec2(t *testing.T) {
	tr := newTree()
	label := map[string][]byte{"security.selinux": []byte("u:object_r:mediacodec_exec:s0\x00")}
	conf := map[string][]byte{"security.selinux": []byte("u:object_r:vendor_configs_file:s0\x00")}
	tr.write("vendor/bin/hw/android.hardware.media.c2@1.0-service-goldfish", []byte("elf"))
	gf := tr.get("vendor/bin/hw/android.hardware.media.c2@1.0-service-goldfish")
	gf.mode, gf.gid, gf.xattrs = 0o755, 2000, label
	for _, p := range []string{"vendor/etc/init/android.hardware.media.c2@1.0-service-goldfish.rc",
		"vendor/etc/vintf/manifest/android.hardware.media.c2@1.0-service-goldfish.xml"} {
		tr.write(p, nil)
		tr.get(p).xattrs = conf
	}
	tr.write("vendor/etc/media_codecs.xml", []byte("<!ATTLIST Include href CDATA #REQUIRED>\n<MediaCodecs>\n    <Include href=\"media_codecs_google_video.xml\" />\n</MediaCodecs>\n"))
	tr.get("vendor/etc/media_codecs.xml").xattrs = conf
	files := map[string][]byte{
		"bin/hw/android.hardware.media.c2@1.2-service-bacon":                 []byte("svc"),
		"etc/init/android.hardware.media.c2@1.2-service-bacon.rc":            []byte("rc"),
		"etc/vintf/manifest/android.hardware.media.c2@1.2-service-bacon.xml": []byte("<manifest/>"),
		"etc/media_codecs_bacon.xml":                                         []byte("<Included/>"),
	}
	if err := addCodec2(tr, files); err != nil {
		t.Fatal(err)
	}
	svc := tr.get("vendor/bin/hw/android.hardware.media.c2@1.2-service-bacon")
	if svc == nil || svc.mode != 0o755 || svc.gid != 2000 || string(svc.xattrs["security.selinux"]) != string(label["security.selinux"]) {
		t.Errorf("service: %+v", svc)
	}
	if e := tr.get("vendor/etc/media_codecs_bacon.xml"); e == nil || string(e.xattrs["security.selinux"]) != string(conf["security.selinux"]) {
		t.Errorf("codec list: %+v", e)
	}
	x, _ := tr.read("vendor/etc/media_codecs.xml")
	want := "<!ATTLIST Include href CDATA #REQUIRED>\n<MediaCodecs>\n    <Include href=\"media_codecs_bacon.xml\" />\n    <Include href=\"media_codecs_google_video.xml\" />\n</MediaCodecs>\n"
	if string(x) != want {
		t.Errorf("media_codecs.xml:\n%s", x)
	}
	if err := addCodec2(tr, files); err != nil {
		t.Fatal(err)
	}
	if y, _ := tr.read("vendor/etc/media_codecs.xml"); string(y) != want {
		t.Errorf("included twice:\n%s", y)
	}
}

// TestDropFeatures: Bluetooth's and telephony's features go from the
// vendor's lists, those of flattened APEXes too (x86_64's), and nothing else
// does (telecom, which tablets have too, stays).
func TestDropFeatures(t *testing.T) {
	tr := newTree()
	apex := "vendor/apex/com.android.hardware.core_permissions/etc/permissions/handheld_core_hardware.prebuilt.xml"
	list := "<permissions>\n    <feature name=\"android.hardware.bluetooth\" />\n    <feature name=\"android.hardware.bluetooth_le\"/>\n    <feature name=\"android.hardware.camera\" />\n" +
		"    <feature name=\"android.hardware.telephony\" />\n    <feature name=\"android.hardware.telephony.radio.access\" />\n    <feature name=\"android.software.telecom\" />\n</permissions>\n"
	tr.write(apex, []byte(list))
	tr.write("vendor/etc/permissions/handheld_core_hardware.xml", []byte(list))
	tr.write("system/etc/permissions/platform.xml", []byte(list))
	if err := dropFeatures(tr); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{apex, "vendor/etc/permissions/handheld_core_hardware.xml"} {
		if b, _ := tr.read(p); strings.Contains(string(b), "bluetooth") || strings.Contains(string(b), "hardware.telephony") ||
			!strings.Contains(string(b), "camera") || !strings.Contains(string(b), "telecom") {
			t.Errorf("%s: %q", p, b)
		}
	}
	if b, _ := tr.read("system/etc/permissions/platform.xml"); string(b) != list {
		t.Errorf("system's list changed: %q", b)
	}
}

// Android 17's libraries: the widths of dumb buffers are not rounded up,
// once.
func TestPatchMinigbmRows(t *testing.T) {
	for n, set := range minigbmRows {
		b := make([]byte, 0x2000)
		for i, p := range set {
			old, _ := hex.DecodeString(p.old)
			copy(b[0x400+0x400*i:], old)
		}
		out, said, err := patchMinigbm(b)
		if err != nil || len(said) != len(set) || strings.Contains(said[0], "already") {
			t.Fatal(n, said, err)
		}
		for i, p := range set {
			nw, _ := hex.DecodeString(p.new)
			if !bytes.Equal(out[0x400+0x400*i:][:len(nw)], nw) {
				t.Errorf("%d %s: not patched", n, p.what)
			}
		}
		if _, said, err := patchMinigbm(out); err != nil || len(said) != len(set) || !strings.Contains(said[0], "already") {
			t.Errorf("%d twice: %v %v", n, said, err)
		}
		// One of them twice: not the library expected.
		old, _ := hex.DecodeString(set[0].old)
		copy(b[0x1800:], old)
		if got, said, err := patchMinigbm(b); err != nil || &got[0] != &b[0] || !strings.Contains(said[0], "left alone") {
			t.Errorf("%d twice in the library: %v %v", n, said, err)
		}
	}
}

// TestPatchMinigbmFiles patches the libraries of the SDK's images
// ($ANDROIDIMG_MINIGBM: their paths, separated by the list separator).
func TestPatchMinigbmFiles(t *testing.T) {
	paths := filepath.SplitList(os.Getenv("ANDROIDIMG_MINIGBM"))
	if len(paths) == 0 {
		t.Skip("ANDROIDIMG_MINIGBM")
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out, said, err := patchMinigbm(b)
		t.Logf("%s: %q %v", p, said, err)
		if err != nil || len(said) == 0 || strings.Contains(said[0], "left alone") {
			t.Errorf("%s: not patched", p)
		}
		if o := os.Getenv("ANDROIDIMG_MINIGBM_OUT"); o != "" {
			os.WriteFile(filepath.Join(o, filepath.Base(p)+".patched"), out, 0o644)
		}
	}
}

// Android 17's vendor: Ethernet is a feature, and the emulator's overlay
// that makes eth0 restricted goes.
func TestAddEthernet(t *testing.T) {
	tr := newTree()
	label := map[string][]byte{"security.selinux": []byte("u:object_r:vendor_configs_file:s0\x00")}
	tr.write("vendor/etc/permissions/android.hardware.wifi.xml", []byte("<permissions/>\n"))
	tr.get("vendor/etc/permissions/android.hardware.wifi.xml").xattrs = label
	tr.write("vendor/overlay/goldfish_overlay_connectivity_google.apk", []byte("PK"))
	tr.write("vendor/overlay/goldfish_overlay_wifi.apk", []byte("PK"))
	addEthernet(tr)
	b, err := tr.read("vendor/etc/permissions/android.hardware.ethernet.xml")
	if err != nil || !strings.Contains(string(b), `<feature name="android.hardware.ethernet" />`) {
		t.Fatalf("the feature: %q, %v", b, err)
	}
	if got := tr.get("vendor/etc/permissions/android.hardware.ethernet.xml").xattrs["security.selinux"]; string(got) != string(label["security.selinux"]) {
		t.Errorf("the feature's label: %q", got)
	}
	if tr.get("vendor/overlay/goldfish_overlay_connectivity_google.apk") != nil {
		t.Error("the connectivity overlay stayed")
	}
	if tr.get("vendor/overlay/goldfish_overlay_wifi.apk") == nil {
		t.Error("another overlay went")
	}
}
