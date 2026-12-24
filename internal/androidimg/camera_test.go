package androidimg

import "testing"

func TestAddCamera(t *testing.T) {
	tr := newTree()
	tr.write("vendor/bin/hw/android.hardware.media.c2@1.0-service-goldfish", []byte("elf"))
	gf := tr.get("vendor/bin/hw/android.hardware.media.c2@1.0-service-goldfish")
	gf.mode, gf.gid, gf.xattrs = 0o755, 2000, map[string][]byte{"security.selinux": []byte("u:object_r:mediacodec_exec:s0\x00")}
	tr.write("vendor/etc/media_codecs.xml", nil)
	tr.get("vendor/etc/media_codecs.xml").mode = 0o644
	tr.write(emulatedCamera+"/bin/hw/android.hardware.camera.provider@2.7-service-google", []byte("elf"))
	tr.write(emulatedCamera+"/etc/android.hardware.camera.provider@2.7-service-google.rc", nil)
	files := map[string][]byte{
		"bin/hw/android.hardware.camera.provider-V1-external-service-bacon": []byte("svc"),
		"etc/init/camera-bacon.rc":       []byte("rc"),
		"etc/external_camera_config.xml": []byte("<ExternalCamera/>"),
		"licenses/AOSP-NOTICE.txt":       []byte("notice"),
	}
	if err := addCamera(tr, files); err != nil {
		t.Fatal(err)
	}
	svc := tr.get("vendor/bin/hw/android.hardware.camera.provider-V1-external-service-bacon")
	if svc == nil || svc.mode != 0o755 || svc.gid != 2000 || string(svc.xattrs["security.selinux"]) != "u:object_r:hal_camera_default_exec:s0\x00" {
		t.Errorf("service: %+v", svc)
	}
	if string(gf.xattrs["security.selinux"]) != "u:object_r:mediacodec_exec:s0\x00" {
		t.Errorf("the goldfish service's label changed: %q", gf.xattrs["security.selinux"])
	}
	if e := tr.get("vendor/etc/external_camera_config.xml"); e == nil || e.mode != 0o644 || string(e.xattrs["security.selinux"]) != "u:object_r:vendor_configs_file:s0\x00" {
		t.Errorf("config: %+v", e)
	}
	if tr.exists("vendor/licenses/AOSP-NOTICE.txt") {
		t.Error("licenses in vendor")
	}
	if tr.exists(emulatedCamera) || tr.exists(emulatedCamera+"/etc/android.hardware.camera.provider@2.7-service-google.rc") {
		t.Error("the emulator's cameras stay")
	}
}
