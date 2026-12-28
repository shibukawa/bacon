package androidimg

import (
	"io/fs"
	"testing"
)

func TestAddIME(t *testing.T) {
	tr := newTree()
	tr.m["vendor"] = &entry{mode: fs.ModeDir | 0o755}
	tr.m["vendor/etc"] = &entry{mode: fs.ModeDir | 0o755, gid: 2000, xattrs: map[string][]byte{"security.selinux": []byte("u:object_r:vendor_configs_file:s0\x00")}}
	if err := addIME(tr, map[string][]byte{"app/BaconIme/BaconIme.apk": []byte("apk"), "licenses/LICENSE": nil}); err != nil {
		t.Fatal(err)
	}
	const label = "u:object_r:vendor_app_file:s0\x00"
	for _, p := range []string{"vendor/app", "vendor/app/BaconIme"} {
		if e := tr.get(p); e == nil || !e.mode.IsDir() || string(e.xattrs["security.selinux"]) != label {
			t.Errorf("%s: %+v", p, e)
		}
	}
	if e := tr.get("vendor/app/BaconIme/BaconIme.apk"); e == nil || e.mode != 0o644 || string(e.xattrs["security.selinux"]) != label {
		t.Errorf("the APK: %+v", e)
	}
	if tr.exists("vendor/licenses/LICENSE") {
		t.Error("licenses in vendor")
	}
}
