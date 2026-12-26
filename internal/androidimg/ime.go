package androidimg

import (
	"fmt"
	"io/fs"
	"maps"
	"path"
	"strings"
)

// addIME puts bacon's input method into vendor: vendor/app/BaconIme, an app
// of the vendor's (vendor_app_file), which bacon makes the input method in
// use once Android has booted (package container's android_ime.go).
func addIME(t *tree, files map[string][]byte) error {
	model := t.get("vendor/etc")
	if model == nil {
		return fmt.Errorf("ime: no vendor/etc to take the owners from")
	}
	label := func() map[string][]byte {
		x := maps.Clone(model.xattrs)
		if x == nil {
			x = map[string][]byte{}
		}
		x["security.selinux"] = append([]byte("u:object_r:vendor_app_file:s0"), 0)
		return x
	}
	for p, b := range files {
		if !strings.HasPrefix(p, "app/") {
			continue // licenses/
		}
		dst := "vendor/" + p
		for d := path.Dir(dst); d != "vendor" && t.get(d) == nil; d = path.Dir(d) {
			t.m[clean(d)] = &entry{mode: fs.ModeDir | 0o755, uid: model.uid, gid: model.gid, mtime: model.mtime, xattrs: label()}
		}
		t.write(dst, b)
		e := t.get(dst)
		e.mode, e.uid, e.gid, e.xattrs = 0o644, model.uid, model.gid, label()
	}
	return nil
}
