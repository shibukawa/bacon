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

// Build assembles the root file system of s into one layer of store and
// saves it as the image name (android:34-hybrid-arm64).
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
	cfg.Config.Cmd = []string{"/system/bin/sh"}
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
