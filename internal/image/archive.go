package image

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/shibukawa/bacon/internal/layerfile"
)

// saveManifest is one entry of manifest.json in a docker save archive.
type saveManifest struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

// SaveTar writes images to w in the docker save format: manifest.json,
// <config hex>.json and <diff id hex>/layer.tar. tags[i] are the names to
// record for ims[i] (short form, e.g. "alpine:latest").
func (s *Store) SaveTar(w io.Writer, ims []*Image, tags [][]string) error {
	tw := tar.NewWriter(w)
	now := time.Now()
	written := map[string]bool{}
	add := func(name string, size int64, r io.Reader) error {
		if written[name] {
			return nil
		}
		written[name] = true
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: size, ModTime: now, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := io.Copy(tw, r)
		return err
	}
	var manifests []saveManifest
	repos := map[string]map[string]string{}
	for i, im := range ims {
		hexID := strings.TrimPrefix(im.ID, "sha256:")
		cfg, _ := s.ConfigBytes(im)
		m := saveManifest{Config: hexID + ".json", RepoTags: tags[i]}
		if m.RepoTags == nil {
			m.RepoTags = []string{}
		}
		if err := add(m.Config, int64(len(cfg)), strings.NewReader(string(cfg))); err != nil {
			return err
		}
		for _, d := range im.Config.RootFS.DiffIDs {
			name := strings.TrimPrefix(d, "sha256:") + "/layer.tar"
			if !written[name] {
				f, err := s.OpenLayer(d)
				if err != nil {
					return fmt.Errorf("layer %s: %w", ShortID(d), err)
				}
				err = add(name, f.Size(), f)
				f.Close()
				if err != nil {
					return err
				}
			}
			m.Layers = append(m.Layers, name)
		}
		for _, t := range tags[i] {
			if j := strings.LastIndex(t, ":"); j > 0 {
				if repos[t[:j]] == nil {
					repos[t[:j]] = map[string]string{}
				}
				if n := len(im.Config.RootFS.DiffIDs); n > 0 {
					repos[t[:j]][t[j+1:]] = strings.TrimPrefix(im.Config.RootFS.DiffIDs[n-1], "sha256:")
				}
			}
		}
		manifests = append(manifests, m)
	}
	mb, _ := json.Marshal(manifests)
	if err := add("manifest.json", int64(len(mb)), strings.NewReader(string(mb))); err != nil {
		return err
	}
	if len(repos) > 0 {
		rb, _ := json.Marshal(repos)
		if err := add("repositories", int64(len(rb)), strings.NewReader(string(rb))); err != nil {
			return err
		}
	}
	return tw.Close()
}

// Loaded is an image read by LoadTar.
type Loaded struct {
	ID   string
	Name string // canonical name, "" if untagged
}

// LoadTar imports images from a docker save archive (also the OCI layout
// that newer Docker versions write alongside manifest.json). Layers may be
// uncompressed, gzip or zstd.
func (s *Store) LoadTar(r io.Reader) ([]Loaded, error) {
	s.importing.Add(1)
	defer s.importing.Add(-1)
	dir, err := os.MkdirTemp(filepath.Join(s.Root, "tmp"), "load-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	// Unpack the archive's regular files to dir: manifest.json may come
	// after the blobs it names.
	files := map[string]string{}
	tr := tar.NewReader(r)
	for i := 0; ; i++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading archive: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		switch h.Typeflag {
		case tar.TypeReg:
			p := filepath.Join(dir, fmt.Sprintf("f%d", i))
			f, err := os.Create(p)
			if err != nil {
				return nil, err
			}
			_, err = io.Copy(f, tr)
			f.Close()
			if err != nil {
				return nil, err
			}
			files[name] = p
		case tar.TypeSymlink, tar.TypeLink:
			// Old docker save links duplicate layers to the first copy.
			target := h.Linkname
			if h.Typeflag == tar.TypeSymlink {
				target = path.Join(path.Dir(name), target)
			}
			if p, ok := files[path.Clean(target)]; ok {
				files[name] = p
			}
		}
	}
	mp, ok := files["manifest.json"]
	if !ok {
		return nil, errors.New("invalid archive: manifest.json not found")
	}
	mb, err := os.ReadFile(mp)
	if err != nil {
		return nil, err
	}
	var manifests []saveManifest
	if err := json.Unmarshal(mb, &manifests); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	var out []Loaded
	for _, m := range manifests {
		cp, ok := files[path.Clean(m.Config)]
		if !ok {
			return out, fmt.Errorf("config %s missing from archive", m.Config)
		}
		raw, err := os.ReadFile(cp)
		if err != nil {
			return out, err
		}
		var cfg Config
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return out, fmt.Errorf("config: %w", err)
		}
		if cfg.Architecture != "" && cfg.Architecture != Arch {
			return out, fmt.Errorf("image architecture %s is not supported (%s only)", cfg.Architecture, Arch)
		}
		if len(cfg.RootFS.DiffIDs) != len(m.Layers) {
			return out, errors.New("layer count mismatch between manifest and config")
		}
		var total int64
		for i, l := range m.Layers {
			p, ok := files[path.Clean(l)]
			if !ok {
				return out, fmt.Errorf("layer %s missing from archive", l)
			}
			n, err := s.importLayer(p, cfg.RootFS.DiffIDs[i])
			if err != nil {
				return out, fmt.Errorf("layer %s: %w", ShortID(cfg.RootFS.DiffIDs[i]), err)
			}
			total += n
		}
		im := &Image{ID: Digest(raw), Config: cfg, RawConfig: raw, Size: total, Created: time.Now()}
		for _, t := range m.RepoTags {
			im.Names = append(im.Names, NormalizeName(t))
		}
		s.putBlob(raw)
		if b, err := os.ReadFile(s.imagePath(im.ID)); err == nil {
			// Already here (e.g. pulled): keep that record, which knows
			// where the image came from, and add the names.
			var old Image
			if json.Unmarshal(b, &old) == nil && old.ID == im.ID {
				old.Names = append(old.Names, im.Names...)
				im = &old
			}
		}
		if err := s.Save(im); err != nil {
			return out, err
		}
		if len(m.RepoTags) == 0 {
			out = append(out, Loaded{ID: im.ID})
		}
		for _, t := range m.RepoTags {
			out = append(out, Loaded{ID: im.ID, Name: NormalizeName(t)})
		}
	}
	return out, nil
}

// importLayer stores the layer in file p (uncompressing it if needed) as
// diffID and returns its uncompressed size.
func (s *Store) importLayer(p, diffID string) (int64, error) {
	if size, err := s.LayerSize(diffID); err == nil && verifyFile(s.LayerPath(diffID), diffID) {
		return size, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	var src io.Reader = br
	magic, _ := br.Peek(4)
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		zr, err := gzip.NewReader(br)
		if err != nil {
			return 0, err
		}
		defer zr.Close()
		src = zr
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		zr, err := zstd.NewReader(br)
		if err != nil {
			return 0, err
		}
		defer zr.Close()
		src = zr
	}
	tmp, err := os.CreateTemp(filepath.Join(s.Root, "tmp"), "layer-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	lw := layerfile.NewWriter(tmp)
	n, err := io.Copy(io.MultiWriter(lw, h), src)
	if err != nil {
		return 0, err
	}
	if err := lw.Close(); err != nil {
		return 0, err
	}
	if HashDigest(h) != diffID {
		return 0, errors.New("layer diff ID mismatch")
	}
	if err := syncFile(tmp); err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	return n, os.Rename(tmp.Name(), s.layerIn(s.Root, diffID))
}

// RemoveUnusedLayers deletes layer files that no stored image and none of
// extra uses, and returns the bytes freed. It does nothing while a pull or
// load may be writing layers of an image not saved yet.
func (s *Store) RemoveUnusedLayers(extra []*Image) int64 {
	if s.importing.Load() > 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ims, err := s.Images()
	if err != nil {
		return 0
	}
	used := map[string]bool{}
	for _, im := range append(ims, extra...) {
		if im == nil {
			continue
		}
		for _, d := range im.Config.RootFS.DiffIDs {
			used[LayerName(d)] = true
		}
	}
	var freed int64
	// Configs and manifests of removed images.
	keep := map[string]bool{}
	for _, im := range append(ims, extra...) {
		if im != nil {
			keep[filepath.Base(s.blobPath(im.ID))] = true
			if im.ManifestDigest != "" {
				keep[filepath.Base(s.blobPath(im.ManifestDigest))] = true
			}
		}
	}
	if ents, err := os.ReadDir(filepath.Join(s.Root, "blobs")); err == nil {
		for _, e := range ents {
			if n := e.Name(); strings.HasPrefix(n, "sha256_") && !strings.Contains(n, ".") && !keep[n] {
				if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > time.Hour && os.Remove(filepath.Join(s.Root, "blobs", n)) == nil {
					freed += fi.Size()
				}
			}
		}
	}
	dirs := []string{s.Root}
	if s.cached() {
		dirs = append(dirs, s.Cache)
	}
	for _, dir := range dirs {
		freed += s.removeLayersIn(dir, used)
	}
	return freed
}

// removeLayersIn deletes the layers in dir that are not used.
func (s *Store) removeLayersIn(dir string, used map[string]bool) (freed int64) {
	ents, err := os.ReadDir(filepath.Join(dir, "layers"))
	if err != nil {
		return 0
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), layerExt) || used[e.Name()] {
			continue
		}
		p := filepath.Join(dir, "layers", e.Name())
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < time.Hour {
			// Perhaps just pulled by another bacon process that has not
			// saved the image yet.
			continue
		}
		if os.Remove(p) == nil {
			freed += fi.Size()
			os.Remove(filepath.Join(s.Root, "blobs", strings.TrimSuffix(e.Name(), layerExt)+".gz.json"))
		}
	}
	return freed
}
