package androidimg

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

// imageEnv is the environment of Android's shell (/system/etc/init's).
var imageEnv = []string{
	"PATH=/product/bin:/apex/com.android.runtime/bin:/apex/com.android.art/bin:/system_ext/bin:/system/bin:/system/xbin:/odm/bin:/vendor/bin:/vendor/xbin",
	"ANDROID_ROOT=/system", "ANDROID_DATA=/data", "ANDROID_ART_ROOT=/apex/com.android.art",
	"ANDROID_I18N_ROOT=/apex/com.android.i18n", "ANDROID_TZDATA_ROOT=/apex/com.android.tzdata",
}

// InitCmd is the images' command: Android's init, from its second stage
// (selinux_setup: there is no first-stage ramdisk). The directories that
// the first stage would have made are there: /mnt/vendor and /mnt/product
// in the image, /dev/socket and /dev/dm-user from bacon's kernel. (Images
// made before started it from a shell that made them; Android 17's shell
// cannot run before apexd, its linker being in an APEX.)
var InitCmd = []string{"/system/bin/init", "selinux_setup"}

// Label marks the images that Build makes (its value is Android's version),
// so that the old ones can be told apart: bacon android pull prunes those
// that lost their name to a newer pull.
const Label = "io.github.shibukawa.bacon.android"

// Build assembles the root file system of s into one layer of store and
// saves it as the image name (android:34-hybrid-arm64), with Label.
func Build(s *Sources, store *image.Store, name string, progress func(done, total int64)) (*image.Image, error) {
	t, err := assemble(s)
	if err != nil {
		return nil, err
	}
	diffID, size, err := store.AddLayer(func(w io.Writer) error { return t.writeTar(w, progress) })
	if err != nil {
		return nil, fmt.Errorf("the layer: %w", err)
	}
	var cfg image.Config
	cfg.Architecture, cfg.OS = "arm64", "linux"
	if s.abi() == "x86_64" {
		cfg.Architecture = "amd64"
	}
	cfg.Config.Env = imageEnv
	cfg.Config.Cmd = InitCmd
	cfg.Config.Labels = map[string]string{Label: "14"}
	cfg.RootFS.Type = "layers"
	cfg.RootFS.DiffIDs = []string{diffID}
	cfg.Created = time.Now().UTC().Format(time.RFC3339)
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	id := image.Digest(raw)
	im := &image.Image{ID: id, Digest: id, RawConfig: raw, Config: cfg, Size: size, Created: time.Now(),
		Names: []string{image.NormalizeName(name)}}
	if err := store.Save(im); err != nil {
		return nil, err
	}
	return im, nil
}
