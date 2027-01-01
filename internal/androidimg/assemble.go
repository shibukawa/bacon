// Package androidimg makes bacon's Android image from Google's and AOSP's
// downloads, in Go: the SDK's system image (system, system_ext, product,
// with Google's apps) on the vendor and odm of a Cuttlefish build, whose
// graphics run in the guest, with what bacon changes in them. It was
// tools/android's convert.sh and mkroot.sh.
package androidimg

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/shibukawa/bacon/internal/androidfs"
)

// Sources are the file systems an image is made of.
type Sources struct {
	System, SystemExt, Product androidfs.FS      // the SDK's
	SDKVendor                  androidfs.FS      // the SDK's vendor, for the HALs taken from it
	Vendor, ODM                androidfs.FS      // Cuttlefish's
	VendorBootconfig           []byte            // Cuttlefish's vendor_boot's bootconfig
	Venus                      []byte            // Mesa's vulkan.virtio.so, or nil
	Codec2                     map[string][]byte // bacon's Codec2 HAL, by path in vendor, or nil
	Camera                     map[string][]byte // bacon's camera HAL, by path in vendor, or nil
	Vulkan                     map[string][]byte // SwiftShader (lib64/hw/vulkan.pastel.so), by path in vendor, or nil
	IME                        map[string][]byte // bacon's input method, by path in vendor, or nil
	ABI                        string            // arm64-v8a ("" too) or x86_64
	Log                        func(format string, args ...any)
}

// abi is the image's ABI.
func (s *Sources) abi() string {
	if s.ABI == "" {
		return "arm64-v8a"
	}
	return s.ABI
}

func (s *Sources) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log(format, args...)
	}
}

// The HALs of Cuttlefish's vendor that talk to its host (KeyMint,
// gatekeeper and oemlock over /dev/hvc*), and its boot HAL: there are no
// A/B slots (no misc partition), and vold waits for it.
var cuttlefishHALs = []string{
	"bin/hw/android.hardware.security.keymint-service.rust", "bin/hw/android.hardware.gatekeeper-service.remote",
	"bin/hw/android.hardware.oemlock-service.remote", "etc/init/android.hardware.security.keymint-service.rust.rc",
	"etc/init/android.hardware.gatekeeper-service.remote.rc", "etc/init/android.hardware.oemlock-service.remote.rc",
	"etc/vintf/manifest/android.hardware.security.keymint-service.rust.xml",
	"etc/vintf/manifest/android.hardware.security.secureclock-service.rust.xml",
	"etc/vintf/manifest/android.hardware.security.sharedsecret-service.rust.xml",
	"etc/vintf/manifest/android.hardware.gatekeeper-service.remote.xml",
	"etc/vintf/manifest/android.hardware.oemlock-service.remote.xml",
	"etc/permissions/android.hardware.hardware_keystore.rust-keymint.xml",
	"bin/hw/android.hardware.boot-service.default", "etc/init/android.hardware.boot-service.default.rc",
	"etc/vintf/manifest/android.hardware.boot-service.default.xml",
	// AOSP's example sensors, which read the same for ever (the device lies
	// on its back); and the hinge it has, which a phone has not.
	"bin/hw/android.hardware.sensors-service.example", "etc/init/sensors-default.rc",
	"etc/vintf/manifest/sensors-default.xml", "etc/permissions/android.hardware.sensor.hinge_angle.xml",
}

// The software ones of the SDK's vendor that take their place.
var sdkHALs = []string{
	"bin/hw/android.hardware.security.keymint-service", "bin/hw/android.hardware.gatekeeper@1.0-service.software",
	"etc/init/android.hardware.security.keymint-service.rc", "etc/init/android.hardware.gatekeeper@1.0-service.software.rc",
	"etc/vintf/manifest/android.hardware.security.keymint-service.xml",
	"etc/vintf/manifest/android.hardware.security.secureclock-service.xml",
	"etc/vintf/manifest/android.hardware.security.sharedsecret-service.xml",
	"etc/vintf/manifest/android.hardware.gatekeeper@1.0-service.software.xml",
	// Its 64-bit audio HAL in place of a 32-bit build of the same (bacon
	// runs no 32-bit code).
	"bin/hw/android.hardware.audio.service",
	// The emulator's video decoders (c2.goldfish.*), which bacon serves on
	// the host's hardware (/dev/goldfish_address_space), with their codec
	// lists.
	"bin/hw/android.hardware.media.c2@1.0-service-goldfish",
	"etc/init/android.hardware.media.c2@1.0-service-goldfish.rc",
	"etc/vintf/manifest/android.hardware.media.c2@1.0-service-goldfish.xml",
	"etc/seccomp_policy/android.hardware.media.c2@1.2-default-seccomp_policy",
	"etc/media_codecs.xml", "etc/media_codecs_google_video.xml",
	// The emulator's sensors, under AOSP's multihal, which bacon serves as
	// the emulator does (its qemu pipe qemud:sensors, on vsock): gravity
	// turns with the screen.
	"bin/hw/android.hardware.sensors-service.multihal", "etc/init/android.hardware.sensors-service-multihal.rc",
	"etc/vintf/manifest/android.hardware.sensors-multihal.xml", "etc/sensors/hals.conf",
	"lib64/hw/android.hardware.sensors@2.1-impl.ranchu.so",
}

// No Wi-Fi and no Bluetooth: Cuttlefish's come from its host (a virtual
// wlan0 over cfg80211, Bluetooth over /dev/hvc5, nlinterceptor between
// wificond and the host), which bacon has none of. Without their HALs
// Android runs as a device whose Wi-Fi finds no chip, instead of restarting
// them for ever. Wi-Fi stays a feature: Google's apps take WifiManager for
// granted. Bluetooth does not.
var radioHALs = []string{
	"bin/hw/android.hardware.bluetooth-service.default", "etc/init/bluetooth-service-default.rc",
	"etc/vintf/manifest/bluetooth-service-default.xml", "etc/vintf/manifest/bluetooth_audio.xml",
	"etc/permissions/android.hardware.bluetooth.xml", "etc/permissions/android.hardware.bluetooth_le.xml",
	"bin/hw/android.hardware.net.nlinterceptor-service.default", "etc/init/nlinterceptor-default.rc",
	"etc/vintf/manifest/nlinterceptor-default.xml",
	"bin/hw/android.hardware.wifi-service", "bin/hw/hostapd", "bin/hw/wpa_supplicant", "bin/init.wifi", "bin/setup_wifi",
	"etc/init/android.hardware.wifi-service.rc", "etc/init/hostapd.android.rc", "etc/init/init.wifi.sh.rc",
	"etc/init/setup_wifi.rc", "etc/init/wpa_supplicant.rc", "etc/vintf/manifest/android.hardware.wifi-service.xml",
	"etc/vintf/manifest/android.hardware.wifi.hostapd.xml", "etc/vintf/manifest/android.hardware.wifi.supplicant.xml",
	"etc/permissions/android.hardware.wifi.direct.xml",
	"etc/permissions/android.hardware.wifi.passpoint.xml", "bin/bt_vhci_forwarder", "etc/init/bt_vhci_forwarder.rc",
	// No modem either: Cuttlefish's RIL talks to a modem simulator on its
	// host. Without one it never serves the radio HALs that its manifest
	// declares, and com.android.phone waits for them at boot
	// (waitForDeclaredService) until it is killed for not answering (an
	// ANR), over and over. Without the RIL, its manifest and the telephony
	// features, Android runs as a tablet without a modem does.
	"bin/hw/libcuttlefish-rild", "etc/init/rild_cuttlefish.rc", "etc/vintf/manifest/android.hardware.radio@2.1.xml",
	"etc/permissions/android.hardware.telephony.gsm.xml", "etc/permissions/android.hardware.telephony.ims.xml",
	"etc/permissions/android.hardware.telephony.satellite.xml",
	// The SDK's RIL talks AT to the emulator's modem over its pipe: without
	// one it dies at start, over and over, and com.android.phone waits for
	// it as above. Its telephony features are in handheld_core_hardware.xml
	// (dropFeatures).
	"bin/hw/android.hardware.radio-service.ranchu", "etc/init/android.hardware.radio.ranchu.rc",
	"etc/vintf/manifest/android.hardware.radio.ranchu.xml",
}

// No device lock: its service (DeviceLockService) is an APEX system service,
// which system_server finds in the AndroidManifest.xml of the APEX file, and
// with flattened APEXes there is none (PackageManager knows no APEX
// packages). The controller app would crash at every boot on the missing
// service; the feature that its APEX declares goes with it.
// framework-devicelock.jar stays: it is in BOOTCLASSPATH.
var droppedAPEXParts = []string{
	"system/apex/com.android.devicelock/priv-app",
	"system/apex/com.android.devicelock/etc/permissions",
}

// Bootconfig is Cuttlefish's boot parameters without A/B slots (no misc
// partition), and those that its launcher adds for graphics in the guest
// (ANGLE on SwiftShader, minigbm, the composer on DRM), with the fstab of
// bacon (/data on tmpfs). bacon adds what depends on the container (the
// GPU, the video decoders).
func Bootconfig(vendorBoot []byte) []byte {
	var b bytes.Buffer
	for _, l := range strings.Split(strings.ReplaceAll(string(vendorBoot), "\x00", "\n"), "\n") {
		if l == "" || strings.Contains(l, "slot_suffix") || strings.Contains(l, "fstab_suffix") {
			continue
		}
		b.WriteString(l + "\n")
	}
	for _, l := range []string{
		"androidboot.fstab_suffix=bacon", "androidboot.lcd_density=320",
		"androidboot.hardware.egl=angle", "androidboot.hardware.vulkan=pastel",
		"androidboot.hardware.gralloc=minigbm", "androidboot.hardware.hwcomposer=ranchu",
		"androidboot.hardware.hwcomposer.mode=client", "androidboot.hardware.hwcomposer.display_finder_mode=drm",
		"androidboot.cpuvulkan.version=4202496", "androidboot.opengles.version=196609",
		"androidboot.serialno=BACON0001", "androidboot.verifiedbootstate=orange",
	} {
		b.WriteString(l + "\n")
	}
	return b.Bytes()
}

// SDKBootconfig is what the emulator says at boot to the SDK's vendor
// (Android 17's, which runs graphics in the guest: minigbm, the composer on
// DRM, ANGLE of the system), with bacon's: its fstab (/data on tmpfs).
// bacon adds what depends on the container (the GPU's Vulkan, the codecs).
func SDKBootconfig() []byte {
	var b bytes.Buffer
	for _, l := range []string{
		"androidboot.hardware=ranchu", "androidboot.fstab_suffix=bacon", "androidboot.lcd_density=320",
		// init.ranchu.rc reads ro.boot.hardwareegl.
		"androidboot.hardwareegl=angle", "androidboot.hardware.egl=angle", "androidboot.hardware.vulkan=pastel",
		"androidboot.hardware.gralloc=minigbm", "androidboot.hardware.hwcomposer=ranchu",
		"androidboot.hardware.hwcomposer.mode=client", "androidboot.hardware.hwcomposer.display_finder_mode=drm",
		"androidboot.opengles.version=196609", "androidboot.debug.hwui.renderer=skiagl",
		"androidboot.qemu.cpuvulkan.version=4202496", // Vulkan 1.2 of SwiftShader
		"androidboot.serialno=BACON0001", "androidboot.verifiedbootstate=orange",
		// For bacon's kernel: its display is to call itself virtio-gpu,
		// as the emulator's composer takes no other.
		"androidboot.bacon.drm=virtio_gpu",
	} {
		b.WriteString(l + "\n")
	}
	return b.Bytes()
}

// cuttlefishVendor puts the SDK's HALs in Cuttlefish's vendor in place of
// those that talk to Cuttlefish's host.
func cuttlefishVendor(t *tree, s *Sources) error {
	for _, f := range cuttlefishHALs {
		t.remove("vendor/" + f)
	}
	if err := t.copyFrom("vendor", s.SDKVendor, false, sdkHALs...); err != nil {
		return fmt.Errorf("the SDK's vendor: %w", err)
	}
	// Their libraries: those of the SDK's vendor that the other has not.
	if err := t.copyFrom("vendor", s.SDKVendor, true, "lib64"); err != nil {
		return fmt.Errorf("the SDK's vendor: %w", err)
	}
	return nil
}

// assemble makes the root file system.
func assemble(s *Sources) (*tree, error) {
	t := newTree()
	for _, p := range []struct {
		dir string
		f   androidfs.FS
	}{{"", s.System}, {"system_ext", s.SystemExt}, {"product", s.Product}, {"vendor", s.Vendor}} {
		if err := t.addFS(p.dir, p.f); err != nil {
			return nil, fmt.Errorf("%s: %w", p.dir, err)
		}
	}
	if s.ODM != nil { // Cuttlefish's vendor, with some of the SDK's
		if err := cuttlefishVendor(t, s); err != nil {
			return nil, err
		}
	}
	for _, name := range []string{"media_codecs.xml", "media_codecs_google_video.xml"} {
		if err := t.edit("vendor/etc/"+name, func(x string) string { return editCodecs(name, x) }); err != nil {
			return nil, err
		}
	}
	if lib := "vendor/lib64/libminigbm_gralloc.so"; t.get(lib) != nil {
		b, err := t.read(lib)
		if err != nil {
			return nil, err
		}
		b, said, err := patchMinigbm(b)
		if err != nil {
			return nil, err
		}
		for _, m := range said {
			s.logf("%s", m)
		}
		t.write(lib, b)
	}
	if s.ODM != nil {
		t.remove("odm")
		if err := t.addFS("odm", s.ODM); err != nil {
			return nil, fmt.Errorf("odm: %w", err)
		}
	}
	for _, f := range radioHALs {
		t.remove("vendor/" + f)
	}
	// Cuttlefish's x86_64 vendor has its Bluetooth HAL and features in an
	// APEX; Bluetooth's features go with its HAL wherever the vendor says
	// them (handheld_core_hardware.xml, an APEX of permissions). Before,
	// GMS's Nearby crashed for ever without a Bluetooth service, and Chrome,
	// which needs GMS's fonts, with it.
	t.remove("vendor/apex/com.google.cf.bt.apex")
	t.remove("vendor/apex/com.google.cf.bt")
	// Cuttlefish relabels /vendor at boot, which a device's read-only
	// vendor shrugs off; here it would give the flattened APEXes in
	// /vendor/apex the label of the rest of vendor, and init would start
	// none of their HALs.
	restorecon := regexp.MustCompile(`^ *restorecon_recursive /vendor$`)
	for p := range t.m {
		if path.Dir(p) == "vendor/etc/init" && strings.HasSuffix(p, ".rc") {
			if err := t.edit(p, func(x string) string { return deleteLines(x, restorecon.MatchString) }); err != nil {
				return nil, err
			}
		}
	}
	// There are no block devices: /data is a tmpfs that mount_all mounts
	// (androidboot.fstab_suffix=bacon), unencrypted, which lets zygote start.
	const fstab = "tmpfs /data tmpfs nodev,noatime,nosuid,mode=0771,uid=1000,gid=1000 latemount\n"
	t.write("vendor/etc/fstab.bacon", []byte(fstab))
	if s.ODM != nil {
		t.write("bootconfig", Bootconfig(s.VendorBootconfig))
	} else {
		// The emulator's vendor mounts fstab.ranchu, whatever the suffix.
		t.write("bootconfig", SDKBootconfig())
		t.write("vendor/etc/fstab.ranchu", []byte(fstab))
		addRC(t, "bacon-ranchu.rc", ranchuRC)
		for _, p := range sdkDroppedAPEXes {
			t.remove(p)
		}
		addEthernet(t)
	}
	addNoMic(t, s.logf)
	addTimeZone(t)
	t.mkdir("mnt/vendor") // the first stage's (InitCmd)
	t.mkdir("mnt/product")
	// Android 14's apexd takes flattened APEXes, which bacon makes (it had
	// no loop devices); Android 15 and later's only the APEX files, which
	// it mounts from loop devices.
	flat := s.ODM != nil
	if flat {
		if err := flattenAPEXes(t, s); err != nil {
			return nil, err
		}
	} else if err := decompressAPEXes(t, s); err != nil {
		return nil, err
	}
	// After the APEXes are flattened: x86_64's says the features in one
	// (com.android.hardware.core_permissions).
	if err := dropFeatures(t); err != nil {
		return nil, err
	}
	for _, p := range droppedAPEXParts {
		t.remove(p)
	}
	if err := decompressStubApps(t, s); err != nil {
		return nil, err
	}
	if err := editProps(t, s.abi(), flat); err != nil {
		return nil, err
	}
	if s.Codec2 != nil {
		if err := addCodec2(t, s.Codec2); err != nil {
			return nil, err
		}
	}
	if s.IME != nil {
		if err := addIME(t, s.IME); err != nil {
			return nil, err
		}
	}
	if s.Camera != nil {
		if err := addCamera(t, s.Camera); err != nil {
			return nil, err
		}
	}
	if s.Vulkan != nil {
		addVulkan(t, s.Vulkan)
	}
	if s.Venus != nil {
		// Mesa's Venus for Cuttlefish's graphics: Vulkan on the host's GPU,
		// which bacon chooses for containers with the GPU
		// (ro.hardware.vulkan=virtio; SwiftShader stays for the others).
		p := "vendor/lib64/hw/vulkan.virtio.so"
		t.write(p, s.Venus)
		for _, sib := range []string{"vendor/lib64/hw/vulkan.pastel.so", "vendor/lib64/hw/vulkan.ranchu.so"} {
			if e := t.get(sib); e != nil {
				t.get(p).xattrs = e.xattrs
				break
			}
		}
	}
	return t, nil
}

func deleteLines(s string, drop func(string) bool) string {
	lines := strings.SplitAfter(s, "\n")
	out := lines[:0]
	for _, l := range lines {
		if !drop(strings.TrimRight(l, "\n")) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "")
}

// editProps changes the build properties as bacon runs Android.
func editProps(t *tree, abi string, flatAPEXes bool) error {
	abilist := regexp.MustCompile(`(?m)^(ro\.[a-z]*\.product\.cpu\.abilist)=.*$`)
	abilist32 := regexp.MustCompile(`(?m)^ro\.[a-z]*\.product\.cpu\.abilist32=.*(\n|$)`)
	fingerprint := regexp.MustCompile(`(?m)^(ro\.[a-z]*\.build\.fingerprint)=.*$`)
	sys, err := t.read("system/build.prop")
	if err != nil {
		return err
	}
	fp := ""
	if m := regexp.MustCompile(`(?m)^ro\.system\.build\.fingerprint=(.*)$`).FindStringSubmatch(string(sys)); m != nil {
		fp = m[1]
	}
	for _, p := range []string{"vendor/build.prop", "odm/etc/build.prop"} {
		err := t.edit(p, func(x string) string {
			if p == "vendor/build.prop" && flatAPEXes {
				// Flattened APEXes, which apexd bind-mounts (there are no
				// loop devices).
				x = regexp.MustCompile(`(?m)^ro\.apex\.updatable=true$`).ReplaceAllString(x, "ro.apex.updatable=false")
			}
			// 64-bit only: bacon runs no 32-bit code (nor do Apple's CPUs
			// 32-bit ARM). A vendor built for both (Cuttlefish's) would
			// start 32-bit programs and zygote32.
			x = abilist.ReplaceAllString(x, "${1}="+abi)
			x = abilist32.ReplaceAllString(x, "")
			x = regexp.MustCompile(`(?m)^ro\.zygote=zygote64_32$`).ReplaceAllString(x, "ro.zygote=zygote64")
			// Another device's vendor has a fingerprint of its own: Android
			// takes the difference from system's for a broken build and
			// says so at every boot.
			if fp != "" {
				x = fingerprint.ReplaceAllString(x, "${1}="+fp)
			}
			if p == "vendor/build.prop" {
				x = withNewline(x) + "dalvik.vm.dex2oat64.enabled=true\n" // not dex2oat32
			}
			return x
		})
		if err != nil {
			return err
		}
	}
	// There is one mount namespace: zygote cannot hide other apps' data
	// from an app (it would mount over /data/data for all).
	return t.edit("product/etc/build.prop", func(x string) string {
		return withNewline(x) + "persist.zygote.app_data_isolation=false\npersist.zygote.vol_data_isolation=false\n"
	})
}

// withNewline ends s with a newline, so that a line added after it is one.
func withNewline(s string) string {
	if s != "" && !strings.HasSuffix(s, "\n") {
		return s + "\n"
	}
	return s
}

// flattenAPEXes unpacks each APEX to a directory beside where it was,
// which apexd bind-mounts at /apex/NAME when ro.apex.updatable is false
// (there are no loop devices). /apex/NAME links to it, for programs run
// without init, and apex-info-list.xml lists them for linkerconfig; init
// hides both under the tmpfs it mounts on /apex. An APEX's files keep the
// SELinux labels they have in it (its file_contexts labels them when it is
// built).
func flattenAPEXes(t *tree, s *Sources) error {
	var apexes []string
	for _, dir := range []string{"system/apex", "system_ext/apex", "product/apex", "vendor/apex"} {
		var here []string
		for p, e := range t.m {
			if path.Dir(p) == dir && strings.HasSuffix(p, ".apex") && e.mode.IsRegular() {
				here = append(here, p)
			}
		}
		sort.Strings(here)
		apexes = append(apexes, here...)
	}
	var list strings.Builder
	for _, a := range apexes {
		e := t.get(a)
		if e.open == nil {
			return fmt.Errorf("%s: changed APEX", a)
		}
		raw, err := e.open()
		if err != nil {
			return err
		}
		name, ver, payload, err := openAPEX(raw, e.size)
		if err != nil {
			return fmt.Errorf("%s: %w", a, err)
		}
		t.remove(a)
		if e := t.get("apex/" + name); e != nil && e.mode&fs.ModeSymlink != 0 {
			s.logf("dup %s (%s)", name, a)
			continue
		}
		f, err := androidfs.Open(payload)
		if err != nil {
			return fmt.Errorf("%s: %w", a, err)
		}
		dir := path.Dir(a) + "/" + name
		if err := t.addFS(dir, f); err != nil {
			return fmt.Errorf("%s: %w", a, err)
		}
		t.symlink("apex/"+name, "/"+dir)
		_, isEROFS := f.(*androidfs.EROFS)
		kind := "ext4"
		if isEROFS {
			kind = "erofs"
		}
		s.logf("%s <- %s (%s)", name, path.Base(a), kind)
		part := strings.ToUpper(strings.SplitN(dir, "/", 2)[0])
		fmt.Fprintf(&list, "    <apex-info moduleName=\"%s\" modulePath=\"/%s\" preinstalledModulePath=\"/%s\" versionCode=\"%d\" versionName=\"\" isFactory=\"true\" isActive=\"true\" lastUpdateMillis=\"0\" provideSharedApexLibs=\"false\" partition=\"%s\"/>\n",
			name, dir, dir, ver, part)
	}
	// APEXes link the libraries they share to /apex/sharedlibs, which apexd
	// makes of the shared libraries' APEX only when it mounts APEX files.
	// The links go to that APEX where apexd mounts it flattened (the same
	// layout).
	var roots []string
	for _, dir := range []string{"system/apex", "system_ext/apex", "vendor/apex"} {
		var here []string
		for p := range t.m {
			if path.Dir(p) == dir {
				here = append(here, p)
			}
		}
		sort.Strings(here)
		roots = append(roots, here...)
	}
	for p, e := range t.m {
		if e.mode&fs.ModeSymlink == 0 || !(strings.HasPrefix(p, "system/apex/") || strings.HasPrefix(p, "system_ext/apex/") || strings.HasPrefix(p, "vendor/apex/")) {
			continue
		}
		rest, ok := strings.CutPrefix(e.link, "/apex/sharedlibs/")
		if !ok {
			continue
		}
		for _, d := range roots {
			if t.exists(d + "/" + rest) {
				e.link = "/apex/" + path.Base(d) + "/" + rest
				break
			}
		}
	}
	t.write("apex/apex-info-list.xml", []byte("<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<apex-info-list>\n"+list.String()+"</apex-info-list>\n"))
	return nil
}

// openAPEX reads an APEX: the name and version of its manifest, and its
// payload's file system image, where it is in r when it is stored (as
// APEXes keep it). A compressed APEX holds the APEX itself as original_apex.
func openAPEX(r io.ReaderAt, size int64) (name string, ver uint64, payload io.ReaderAt, err error) {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return "", 0, nil, err
	}
	if f := zipFile(z, "original_apex"); f != nil {
		inner, n, err := zipEntry(r, f)
		if err != nil {
			return "", 0, nil, err
		}
		return openAPEX(inner, n)
	}
	mf := zipFile(z, "apex_manifest.pb")
	pf := zipFile(z, "apex_payload.img")
	if mf == nil || pf == nil {
		return "", 0, nil, fmt.Errorf("no apex_manifest.pb or apex_payload.img")
	}
	mr, n, err := zipEntry(r, mf)
	if err != nil {
		return "", 0, nil, err
	}
	m := make([]byte, n)
	if _, err := mr.ReadAt(m, 0); err != nil && err != io.EOF {
		return "", 0, nil, err
	}
	name, ver, err = apexManifest(m)
	if err != nil {
		return "", 0, nil, err
	}
	p, _, err := zipEntry(r, pf)
	if err != nil {
		return "", 0, nil, err
	}
	return name, ver, p, nil
}

// decompressAPEXes puts the APEX of each compressed APEX (Android 16's of
// Google's modules: an original_apex in a zip) in its place. apexd would
// decompress them into /data and mount them from there through
// device-mapper with verity, which bacon has not; a pre-installed APEX it
// mounts from its loop device alone.
func decompressAPEXes(t *tree, s *Sources) error {
	var compressed []string
	for p, e := range t.m {
		if (strings.HasSuffix(p, ".apex") || strings.HasSuffix(p, ".capex")) && e.mode.IsRegular() && e.open != nil &&
			slices.Contains([]string{"system/apex", "system_ext/apex", "product/apex", "vendor/apex"}, path.Dir(p)) {
			compressed = append(compressed, p)
		}
	}
	sort.Strings(compressed)
	for _, p := range compressed {
		e := t.get(p)
		raw, err := e.open()
		if err != nil {
			return err
		}
		z, err := zip.NewReader(raw, e.size)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		f := zipFile(z, "original_apex")
		if f == nil {
			continue
		}
		inner := *e
		inner.size = int64(f.UncompressedSize64)
		inner.open = func() (io.ReaderAt, error) {
			r, _, err := zipEntry(raw, f)
			return r, err
		}
		t.remove(p)
		t.m[strings.TrimSuffix(strings.TrimSuffix(p, ".capex"), ".apex")+".apex"] = &inner
		s.logf("decompressed %s", p)
	}
	return nil
}

// decompressStubApps puts each compressed system app (Google's Chrome,
// WebView and Trichrome: a stub in X-Stub and the APK as X/X.apk.gz) in its
// place as the app itself, and drops the stub. PackageManager would
// decompress them at each boot into /data/app, a tmpfs: 560 MB of memory for
// Android 17's. Their native libraries are stored in the APK, page-aligned,
// and load from there.
func decompressStubApps(t *tree, s *Sources) error {
	var stubs []string
	for p, e := range t.m {
		if e.mode.IsDir() && strings.HasSuffix(p, "-Stub") && slices.Contains([]string{"app", "priv-app"}, path.Base(path.Dir(p))) {
			stubs = append(stubs, p)
		}
	}
	sort.Strings(stubs)
	for _, stub := range stubs {
		dir := strings.TrimSuffix(stub, "-Stub")
		var gz []string
		for p, e := range t.m {
			if path.Dir(p) == dir && strings.HasSuffix(p, ".gz") && e.mode.IsRegular() {
				gz = append(gz, p)
			}
		}
		if len(gz) == 0 {
			continue // not a stub of a compressed app
		}
		sort.Strings(gz)
		for _, p := range gz {
			e, err := gunzipped(t.get(p))
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			t.remove(p)
			t.m[strings.TrimSuffix(p, ".gz")] = e
			s.logf("decompressed %s", p)
		}
		t.remove(stub)
	}
	return nil
}

// gunzipped is e, a gzip file of one member, uncompressed: its size is the
// trailer's, and its contents are uncompressed into memory when opened.
func gunzipped(e *entry) (*entry, error) {
	if e.open == nil || e.size < 18 {
		return nil, fmt.Errorf("not a gzip file")
	}
	raw, err := e.open()
	if err != nil {
		return nil, err
	}
	var trailer [4]byte
	if _, err := raw.ReadAt(trailer[:], e.size-4); err != nil {
		return nil, err
	}
	out := *e
	out.size = int64(binary.LittleEndian.Uint32(trailer[:])) // ISIZE: the size mod 2^32
	size := e.size
	out.open = func() (io.ReaderAt, error) {
		raw, err := e.open()
		if err != nil {
			return nil, err
		}
		z, err := gzip.NewReader(io.NewSectionReader(raw, 0, size))
		if err != nil {
			return nil, err
		}
		z.Multistream(false)
		b, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		return bytes.NewReader(b), nil
	}
	return &out, nil
}

func zipFile(z *zip.Reader, name string) *zip.File {
	for _, f := range z.File {
		if f.Name == name {
			return f
		}
	}
	return nil
}

// zipEntry reads a file of a zip in r: where it is when stored, else
// uncompressed into memory.
func zipEntry(r io.ReaderAt, f *zip.File) (io.ReaderAt, int64, error) {
	n := int64(f.UncompressedSize64)
	if f.Method == zip.Store {
		off, err := f.DataOffset()
		if err != nil {
			return nil, 0, err
		}
		return io.NewSectionReader(r, off, n), n, nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil, 0, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, 0, err
	}
	return bytes.NewReader(b), int64(len(b)), nil
}

// apexManifest reads the name (field 1) and version (field 2) of an
// apex_manifest.pb.
func apexManifest(b []byte) (string, uint64, error) {
	var name string
	var ver uint64
	i := 0
	varint := func() (uint64, error) {
		var n uint64
		for s := uint(0); ; s += 7 {
			if i >= len(b) || s > 63 {
				return 0, fmt.Errorf("apex_manifest.pb: bad varint")
			}
			c := b[i]
			i++
			n |= uint64(c&0x7f) << s
			if c < 0x80 {
				return n, nil
			}
		}
	}
	for i < len(b) {
		k, err := varint()
		if err != nil {
			return "", 0, err
		}
		switch k & 7 {
		case 2:
			n, err := varint()
			if err != nil {
				return "", 0, err
			}
			if i+int(n) > len(b) {
				return "", 0, fmt.Errorf("apex_manifest.pb: field out of range")
			}
			if k>>3 == 1 {
				name = string(b[i : i+int(n)])
			}
			i += int(n)
		case 0:
			v, err := varint()
			if err != nil {
				return "", 0, err
			}
			if k>>3 == 2 {
				ver = v
			}
		case 1:
			i += 8
		case 5:
			i += 4
		default:
			return "", 0, fmt.Errorf("apex_manifest.pb: wire type %d", k&7)
		}
	}
	if name == "" {
		return "", 0, fmt.Errorf("apex_manifest.pb: no name")
	}
	return name, ver, nil
}

// addCodec2 puts bacon's Codec2 HAL into vendor: its service with the owner,
// mode and label of the emulator's (mediacodec_exec), its rc, VINTF
// manifest and codec list with those of theirs, and media_codecs.xml
// includes the list first, so that its decoders come before the others.
func addCodec2(t *tree, files map[string][]byte) error {
	// The emulator's Codec2 service: Android 14's (HIDL) or 17's (AIDL).
	like := func(p string) []string {
		switch {
		case strings.HasPrefix(p, "bin/hw/"):
			return []string{"vendor/bin/hw/android.hardware.media.c2@1.0-service-goldfish", "vendor/bin/hw/android.hardware.media.c2-service-goldfish"}
		case strings.HasPrefix(p, "etc/init/"):
			return []string{"vendor/etc/init/android.hardware.media.c2@1.0-service-goldfish.rc", "vendor/etc/init/android.hardware.media.c2-service-goldfish.rc"}
		case strings.HasPrefix(p, "etc/vintf/"):
			return []string{"vendor/etc/vintf/manifest/android.hardware.media.c2@1.0-service-goldfish.xml", "vendor/etc/vintf/manifest/android.hardware.media.c2-service-goldfish.xml"}
		}
		return []string{"vendor/etc/media_codecs.xml"}
	}
	var list string
	for p, b := range files {
		model := t.first(like(p)...)
		if model == nil {
			return fmt.Errorf("codec2: no %s to take the attributes of %s from", like(p)[0], p)
		}
		dst := "vendor/" + p
		t.write(dst, b)
		e := t.get(dst)
		e.mode, e.uid, e.gid, e.xattrs = model.mode, model.uid, model.gid, model.xattrs
		if strings.HasPrefix(p, "etc/media_codecs_") {
			list = path.Base(p)
		}
	}
	if list == "" {
		return nil
	}
	include := `<Include href="` + list + `" />`
	return t.edit("vendor/etc/media_codecs.xml", func(x string) string {
		if strings.Contains(x, include) {
			return x
		}
		i := strings.Index(x, "    <Include href=")
		if i < 0 {
			i = strings.Index(x, "</MediaCodecs>")
		}
		if i < 0 {
			return x
		}
		return x[:i] + "    " + include + "\n" + x[i:]
	})
}

// dropFeatures takes Bluetooth's and telephony's features out of vendor's
// permissions, wherever the vendor says them (handheld_core_hardware.xml,
// or an APEX of permissions once it is flattened): there is no Bluetooth
// service and no modem (radioHALs). With Bluetooth's, com.android.bluetooth
// aborts for ever, and GMS's Nearby crashes; with telephony's,
// com.android.phone waits for the radio HALs at each start until it is
// killed for not answering, every 15 s.
func dropFeatures(t *tree) error {
	bluetooth := regexp.MustCompile(`<feature name="android\.hardware\.(bluetooth(_le)?|telephony(\.[a-z_.]+)?)" */>`)
	for p := range t.m {
		if !strings.HasPrefix(p, "vendor/") || !strings.HasSuffix(p, ".xml") {
			continue
		}
		b, err := t.read(p)
		if err != nil || !bluetooth.Match(b) {
			continue
		}
		if err := t.edit(p, func(x string) string {
			return deleteLines(x, func(l string) bool { return bluetooth.MatchString(l) })
		}); err != nil {
			return err
		}
	}
	return nil
}

// timeZoneRC has Android follow the host's time zone, which bacon says at
// each boot (androidboot.bacon.timezone), as the SDK's emulator does: once
// the persistent properties are loaded, which would put back the one
// before, and before zygote starts.
const timeZoneRC = `on property:ro.persistent_properties.ready=true && property:ro.boot.bacon.timezone=*
    setprop persist.sys.timezone ${ro.boot.bacon.timezone}
`

func addTimeZone(t *tree) { addRC(t, "bacon-timezone.rc", timeZoneRC) }

// sdkDroppedAPEXes are the SDK's vendor's APEXes of hardware that bacon
// has not: Thread (the simulated radio's HAL, and its feature), which
// system_server would make a TUN interface for, and crash at boot without.
var sdkDroppedAPEXes = []string{
	"vendor/apex/com.android.hardware.threadnetwork-simulation-rcp.apex",
}

// ethernetFeature is the feature that has system_server run EthernetService.
const ethernetFeature = `<?xml version="1.0" encoding="utf-8"?>
<permissions>
    <feature name="android.hardware.ethernet" />
</permissions>
`

// addEthernet gives the SDK's vendor (Android 17's) its network on eth0,
// as Cuttlefish's has: the emulator's network is its Wi-Fi, and its eth0 a
// link to the emulator alone. So the vendor declares no Ethernet (without
// the feature EthernetService does not run), and its overlay
// goldfish_overlay_connectivity_google makes eth0 a restricted network
// (config_ethernet_interfaces "eth0;11,12,14;;": no NOT_RESTRICTED), which
// no app's request takes: Android had no default network, and apps said
// they were offline. The overlay has nothing else; without it eth0 has
// EthernetTracker's capabilities of a network for all.
func addEthernet(t *tree) {
	for p := range t.m {
		if strings.HasPrefix(p, "vendor/overlay/goldfish_overlay_connectivity") && strings.HasSuffix(p, ".apk") {
			t.remove(p)
		}
	}
	p := "vendor/etc/permissions/android.hardware.ethernet.xml"
	model := t.get("vendor/etc/permissions/android.hardware.wifi.xml")
	t.write(p, []byte(ethernetFeature))
	e := t.get(p)
	if model != nil {
		e.mode, e.uid, e.gid, e.xattrs = model.mode, model.uid, model.gid, model.xattrs
	} else {
		e.xattrs = map[string][]byte{"security.selinux": []byte("u:object_r:vendor_configs_file:s0\x00")}
	}
}

// ranchuRC sets for the SDK's vendor (Android 17's) what the emulator's
// would have from the emulator, or Cuttlefish's set from its boot
// parameters: graphics in the guest (the composer finds the display on DRM
// and composes on the client side, through ANGLE) and the screen's density.
const ranchuRC = `on early-init
    setprop ro.vendor.hwcomposer.mode ${ro.boot.hardware.hwcomposer.mode}
    setprop ro.vendor.hwcomposer.display_finder_mode ${ro.boot.hardware.hwcomposer.display_finder_mode}
    setprop ro.sf.lcd_density ${ro.boot.lcd_density}
`

// addRC adds an init script of bacon's to vendor.
func addRC(t *tree, name, rc string) {
	p := "vendor/etc/init/" + name
	t.write(p, []byte(rc))
	e := t.get(p)
	e.xattrs = map[string][]byte{"security.selinux": []byte("u:object_r:vendor_configs_file:s0\x00")}
}

// addVulkan puts SwiftShader into vendor: Vulkan on the CPU, which ANGLE
// draws with in containers without the GPU (ro.hardware.vulkan=pastel; the
// SDK's vendor has the emulator's alone, for its host). Its files take the
// owners and labels of the vendor's Vulkan driver and libraries.
func addVulkan(t *tree, files map[string][]byte) {
	for p, b := range files {
		model := t.first("vendor/lib64/hw/vulkan.ranchu.so", "vendor/lib64/hw/vulkan.pastel.so")
		if !strings.HasPrefix(p, "lib64/hw/") {
			model = t.first("vendor/lib64/libminigbm_gralloc.so", "vendor/lib64/libcutils.so")
		}
		dst := "vendor/" + p
		t.write(dst, b)
		if model != nil {
			e := t.get(dst)
			e.mode, e.uid, e.gid, e.xattrs = model.mode, model.uid, model.gid, model.xattrs
		}
	}
}
