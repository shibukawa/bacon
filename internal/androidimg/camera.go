package androidimg

import (
	"fmt"
	"maps"
	"strings"
)

// emulatedCamera is the emulator's camera provider (an APEX, flattened
// into vendor/apex), whose cameras are made up scenes.
const emulatedCamera = "vendor/apex/com.google.emulated.camera.provider.hal"

// emulatorCameras are Android 17's emulator's camera providers: the made-up
// scenes, and the host's cameras through the emulator (ranchu).
var emulatorCameras = []string{
	"bin/hw/android.hardware.camera.provider@2.7-service-google", "etc/init/android.hardware.camera.provider@2.7-service-google.rc",
	"etc/vintf/manifest/android.hardware.camera.provider@2.7-service-google.xml",
	"bin/hw/android.hardware.camera.provider.ranchu", "bin/hw/android.hardware.camera.provider.ranchu_minigbm",
	"etc/init/android.hardware.camera.provider.ranchu.rc", "etc/init/android.hardware.camera.provider.ranchu_minigbm.rc",
	"etc/vintf/manifest/android.hardware.camera.provider.ranchu.xml",
}

// addCamera puts bacon's camera HAL into vendor in place of the
// emulator's: the external camera provider of AOSP, on the host's cameras
// that bacon serves as /dev/videoN. A host without a camera has none, and
// Android then has no camera, as a phone without one. The service is
// labelled as the emulator's provider (hal_camera_default_exec), the files
// of etc/ as the vendor's configuration (vendor_configs_file).
func addCamera(t *tree, files map[string][]byte) error {
	exec := t.first("vendor/bin/hw/android.hardware.media.c2@1.0-service-goldfish", "vendor/bin/hw/android.hardware.media.c2-service-goldfish")
	conf := t.get("vendor/etc/media_codecs.xml")
	if exec == nil || conf == nil {
		return fmt.Errorf("camera: no vendor service and configuration to take the owners from")
	}
	for p, b := range files {
		model, label := conf, "u:object_r:vendor_configs_file:s0"
		switch {
		case strings.HasPrefix(p, "bin/hw/"):
			model, label = exec, "u:object_r:hal_camera_default_exec:s0"
		case strings.HasPrefix(p, "etc/"):
		default:
			continue
		}
		dst := "vendor/" + p
		t.write(dst, b)
		e := t.get(dst)
		e.mode, e.uid, e.gid = model.mode, model.uid, model.gid
		e.xattrs = maps.Clone(model.xattrs)
		if e.xattrs == nil {
			e.xattrs = map[string][]byte{}
		}
		e.xattrs["security.selinux"] = append([]byte(label), 0)
	}
	t.remove(emulatedCamera)
	for _, p := range emulatorCameras {
		t.remove("vendor/" + p)
	}
	return nil
}
