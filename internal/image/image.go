// Package image pulls OCI/Docker images from registries and stores their
// layers uncompressed so containers can reference file data in place.
package image

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Arch is the image architecture this build runs (GOARCH naming: arm64, amd64).
const Arch = runtime.GOARCH

// Store is the on-disk image store (TCT_HOME, default ~/.tct).
type Store struct {
	Root string
	mu   sync.Mutex
}

func DefaultRoot() string {
	if v := os.Getenv("TCT_HOME"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".tct")
}

func Open(root string) (*Store, error) {
	for _, d := range []string{"layers", "images", "blobs", "containers", "volumes", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{Root: root}, nil
}

// Config is the subset of the OCI image config we use.
type Config struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Config       struct {
		User         string              `json:"User"`
		Env          []string            `json:"Env"`
		Entrypoint   []string            `json:"Entrypoint"`
		Cmd          []string            `json:"Cmd"`
		WorkingDir   string              `json:"WorkingDir"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		Labels       map[string]string   `json:"Labels"`
		StopSignal   string              `json:"StopSignal"`
		Volumes      map[string]struct{} `json:"Volumes"`
	} `json:"config"`
	RootFS struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
	Created string `json:"created"`
}

// Image is a pulled image record.
type Image struct {
	ID        string          `json:"id"` // config digest
	Names     []string        `json:"names"`
	Config    Config          `json:"config"`
	RawConfig json.RawMessage `json:"raw_config"`
	Size      int64           `json:"size"`
	Created   time.Time       `json:"pulled"`
	Digest    string          `json:"digest"` // manifest digest
}

// LayerPath returns the uncompressed tar for a diff ID.
func (s *Store) LayerPath(diffID string) string {
	return filepath.Join(s.Root, "layers", strings.ReplaceAll(diffID, ":", "_")+".tar")
}

func (s *Store) imagePath(id string) string {
	return filepath.Join(s.Root, "images", strings.ReplaceAll(id, ":", "_")+".json")
}

// Images lists stored images.
func (s *Store) Images() ([]*Image, error) {
	ents, err := os.ReadDir(filepath.Join(s.Root, "images"))
	if err != nil {
		return nil, err
	}
	var out []*Image
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(s.Root, "images", e.Name()))
		if err != nil {
			continue
		}
		var im Image
		if json.Unmarshal(b, &im) == nil {
			out = append(out, &im)
		}
	}
	return out, nil
}

// Lookup finds an image by name, ID or ID prefix.
func (s *Store) Lookup(ref string) (*Image, error) {
	ims, err := s.Images()
	if err != nil {
		return nil, err
	}
	norm := NormalizeName(ref)
	for _, im := range ims {
		for _, n := range im.Names {
			if n == norm {
				return im, nil
			}
		}
	}
	id := strings.TrimPrefix(ref, "sha256:")
	if len(id) >= 4 {
		for _, im := range ims {
			if strings.HasPrefix(strings.TrimPrefix(im.ID, "sha256:"), id) {
				return im, nil
			}
		}
	}
	return nil, fmt.Errorf("image %q not found", ref)
}

func (s *Store) Save(im *Image) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A name belongs to one image: drop it from others.
	ims, _ := s.Images()
	for _, o := range ims {
		if o.ID == im.ID {
			continue
		}
		changed := false
		var keep []string
		for _, n := range o.Names {
			if contains(im.Names, n) {
				changed = true
				continue
			}
			keep = append(keep, n)
		}
		if changed {
			o.Names = keep
			b, _ := json.MarshalIndent(o, "", "  ")
			os.WriteFile(s.imagePath(o.ID), b, 0o644)
		}
	}
	if old, err := os.ReadFile(s.imagePath(im.ID)); err == nil {
		var o Image
		if json.Unmarshal(old, &o) == nil {
			for _, n := range o.Names {
				if !contains(im.Names, n) {
					im.Names = append(im.Names, n)
				}
			}
		}
	}
	b, err := json.MarshalIndent(im, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.imagePath(im.ID), b)
}

func (s *Store) Remove(id string) error {
	return os.Remove(s.imagePath(id))
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// ---- references ----

// Ref is a parsed image reference.
type Ref struct {
	Registry string // e.g. registry-1.docker.io
	Repo     string // e.g. library/alpine
	Tag      string
	Digest   string
}

func (r Ref) String() string {
	reg := r.Registry
	if reg == "registry-1.docker.io" {
		reg = "docker.io"
	}
	s := reg + "/" + r.Repo
	if r.Digest != "" {
		return s + "@" + r.Digest
	}
	return s + ":" + r.Tag
}

// ParseRef parses docker-style references (alpine, user/app:1, ghcr.io/x/y@sha256:..).
func ParseRef(s string) Ref {
	r := Ref{Tag: "latest"}
	if i := strings.Index(s, "@"); i >= 0 {
		r.Digest = s[i+1:]
		s = s[:i]
	}
	if i := strings.LastIndex(s, ":"); i >= 0 && !strings.Contains(s[i:], "/") {
		r.Tag = s[i+1:]
		s = s[:i]
	}
	parts := strings.SplitN(s, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		r.Registry, s = parts[0], parts[1]
	} else {
		r.Registry = "registry-1.docker.io"
	}
	if r.Registry == "docker.io" || r.Registry == "index.docker.io" {
		r.Registry = "registry-1.docker.io"
	}
	if r.Registry == "registry-1.docker.io" && !strings.Contains(s, "/") {
		s = "library/" + s
	}
	r.Repo = s
	return r
}

// NormalizeName returns the canonical name stored for a reference.
func NormalizeName(s string) string { return ParseRef(s).String() }

// ShortName renders a canonical name the way docker does (alpine:latest).
func ShortName(n string) string {
	n = strings.TrimPrefix(n, "docker.io/")
	return strings.TrimPrefix(n, "library/")
}

// ---- registry client ----

type client struct {
	http  *http.Client
	ref   Ref
	token string
}

const (
	mtManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	mtManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	mtOCIIndex     = "application/vnd.oci.image.index.v1+json"
	mtOCIManifest  = "application/vnd.oci.image.manifest.v1+json"
)

func (c *client) scheme() string {
	h := c.ref.Registry
	if strings.HasPrefix(h, "localhost") || strings.HasPrefix(h, "127.0.0.1") {
		return "http"
	}
	return "https"
}

func (c *client) url(kind, ref string) string {
	return fmt.Sprintf("%s://%s/v2/%s/%s/%s", c.scheme(), c.ref.Registry, c.ref.Repo, kind, ref)
}

func (c *client) do(req *http.Request) (*http.Response, error) {
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && c.token == "" {
		auth := resp.Header.Get("Www-Authenticate")
		resp.Body.Close()
		if err := c.authenticate(auth); err != nil {
			return nil, err
		}
		r2 := req.Clone(req.Context())
		r2.Header.Set("Authorization", "Bearer "+c.token)
		return c.http.Do(r2)
	}
	return resp, nil
}

func (c *client) authenticate(hdr string) error {
	if !strings.HasPrefix(hdr, "Bearer ") {
		return fmt.Errorf("unsupported auth: %q", hdr)
	}
	params := map[string]string{}
	for _, kv := range splitParams(hdr[len("Bearer "):]) {
		if i := strings.Index(kv, "="); i > 0 {
			params[kv[:i]] = strings.Trim(kv[i+1:], `"`)
		}
	}
	u := params["realm"] + "?service=" + params["service"]
	if sc := params["scope"]; sc != "" {
		u += "&scope=" + sc
	} else {
		u += "&scope=repository:" + c.ref.Repo + ":pull"
	}
	resp, err := c.http.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("token request: %s", resp.Status)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return err
	}
	c.token = tok.Token
	if c.token == "" {
		c.token = tok.AccessToken
	}
	return nil
}

func splitParams(s string) []string {
	var out []string
	var cur strings.Builder
	inq := false
	for _, ch := range s {
		switch {
		case ch == '"':
			inq = !inq
			cur.WriteRune(ch)
		case ch == ',' && !inq:
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteRune(ch)
		}
	}
	if cur.Len() > 0 {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Variant      string `json:"variant"`
	} `json:"platform"`
}

type manifest struct {
	MediaType string       `json:"mediaType"`
	Config    descriptor   `json:"config"`
	Layers    []descriptor `json:"layers"`
	Manifests []descriptor `json:"manifests"`
}

func (c *client) getManifest(ref string) (*manifest, string, []byte, error) {
	req, _ := http.NewRequest("GET", c.url("manifests", ref), nil)
	req.Header.Set("Accept", strings.Join([]string{mtManifestList, mtManifest, mtOCIIndex, mtOCIManifest}, ", "))
	resp, err := c.do(req)
	if err != nil {
		return nil, "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, "", nil, fmt.Errorf("manifest %s: %s %s", ref, resp.Status, strings.TrimSpace(string(b)))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", nil, err
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, "", nil, err
	}
	if m.MediaType == "" {
		m.MediaType = resp.Header.Get("Content-Type")
	}
	sum := sha256.Sum256(b)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if strings.HasPrefix(ref, "sha256:") && ref != digest {
		return nil, "", nil, fmt.Errorf("manifest digest mismatch")
	}
	return &m, digest, b, nil
}

func (c *client) blob(digest string) (io.ReadCloser, error) {
	req, _ := http.NewRequest("GET", c.url("blobs", digest), nil)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("blob %s: %s", digest, resp.Status)
	}
	return resp.Body, nil
}

// Progress receives pull progress messages.
type Progress func(id, status string, current, total int64)

// Pull downloads the linux image for the host architecture (Arch) and stores it.
func (s *Store) Pull(refStr string, progress Progress) (*Image, error) {
	if progress == nil {
		progress = func(string, string, int64, int64) {}
	}
	ref := ParseRef(refStr)
	c := &client{http: &http.Client{Timeout: 0}, ref: ref}
	tag := ref.Tag
	if ref.Digest != "" {
		tag = ref.Digest
	}
	m, digest, _, err := c.getManifest(tag)
	if err != nil {
		return nil, err
	}
	if len(m.Manifests) > 0 {
		var pick string
		for _, d := range m.Manifests {
			if d.Platform != nil && d.Platform.OS == "linux" && d.Platform.Architecture == Arch {
				if pick == "" || d.Platform.Variant == "v8" {
					pick = d.Digest
				}
			}
		}
		if pick == "" {
			return nil, fmt.Errorf("%s: no linux/%s image in manifest list", refStr, Arch)
		}
		m, _, _, err = c.getManifest(pick)
		if err != nil {
			return nil, err
		}
	}
	cfgRC, err := c.blob(m.Config.Digest)
	if err != nil {
		return nil, err
	}
	rawCfg, err := io.ReadAll(io.LimitReader(cfgRC, 16<<20))
	cfgRC.Close()
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(rawCfg); "sha256:"+hex.EncodeToString(sum[:]) != m.Config.Digest {
		return nil, errors.New("config digest mismatch")
	}
	var cfg Config
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return nil, err
	}
	if cfg.Architecture != "" && cfg.Architecture != Arch {
		return nil, fmt.Errorf("%s: image architecture %s is not supported (%s only)", refStr, cfg.Architecture, Arch)
	}
	if len(cfg.RootFS.DiffIDs) != len(m.Layers) {
		return nil, errors.New("layer count mismatch between manifest and config")
	}
	var total int64
	for i, l := range m.Layers {
		diffID := cfg.RootFS.DiffIDs[i]
		short := shortID(l.Digest)
		if fi, err := os.Stat(s.LayerPath(diffID)); err == nil {
			if verifyFile(s.LayerPath(diffID), diffID) {
				total += fi.Size()
				progress(short, "Already exists", 0, 0)
				continue
			}
			// Corrupted (e.g. lost writes after a host crash): fetch again.
			os.Remove(s.LayerPath(diffID))
		}
		progress(short, "Pulling fs layer", 0, l.Size)
		n, err := s.fetchLayer(c, l, diffID, func(cur int64) { progress(short, "Downloading", cur, l.Size) })
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", short, err)
		}
		total += n
		progress(short, "Pull complete", l.Size, l.Size)
	}
	im := &Image{
		ID: m.Config.Digest, Names: []string{ref.String()}, Config: cfg,
		RawConfig: rawCfg, Size: total, Created: time.Now(), Digest: digest,
	}
	if ref.Digest != "" {
		im.Names = nil
	}
	if err := s.Save(im); err != nil {
		return nil, err
	}
	return im, nil
}

func shortID(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

type countWriter struct {
	n    int64
	cb   func(int64)
	last time.Time
}

func (w *countWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	if time.Since(w.last) > 200*time.Millisecond {
		w.last = time.Now()
		w.cb(w.n)
	}
	return len(p), nil
}

func (s *Store) fetchLayer(c *client, l descriptor, diffID string, cb func(int64)) (int64, error) {
	rc, err := c.blob(l.Digest)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(filepath.Join(s.Root, "tmp"), "layer-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	compressedHash := sha256.New()
	cw := &countWriter{cb: cb}
	src := io.TeeReader(rc, io.MultiWriter(compressedHash, cw))
	var dec io.Reader
	switch {
	case strings.HasSuffix(l.MediaType, "zstd"):
		zr, err := zstd.NewReader(src)
		if err != nil {
			return 0, err
		}
		defer zr.Close()
		dec = zr
	case strings.HasSuffix(l.MediaType, "gzip") || strings.HasSuffix(l.MediaType, ".tar.gzip") || l.MediaType == "":
		gr, err := gzip.NewReader(src)
		if err != nil {
			return 0, err
		}
		defer gr.Close()
		dec = gr
	case strings.HasSuffix(l.MediaType, ".tar"):
		dec = src
	default:
		gr, err := gzip.NewReader(src)
		if err != nil {
			return 0, fmt.Errorf("unsupported layer media type %s", l.MediaType)
		}
		defer gr.Close()
		dec = gr
	}
	diffHash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, diffHash), dec)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, src) // drain trailing bytes for the digest
	if "sha256:"+hex.EncodeToString(compressedHash.Sum(nil)) != l.Digest {
		return 0, errors.New("layer digest mismatch")
	}
	if "sha256:"+hex.EncodeToString(diffHash.Sum(nil)) != diffID {
		return 0, errors.New("layer diff ID mismatch")
	}
	if err := tmp.Sync(); err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	return n, os.Rename(tmp.Name(), s.LayerPath(diffID))
}

// verifyFile checks a file's sha256 against "sha256:<hex>".
func verifyFile(path, digest string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return "sha256:"+hex.EncodeToString(h.Sum(nil)) == digest
}

// VerifyImage reports layers of im that are missing or corrupted.
func (s *Store) VerifyImage(im *Image) []string {
	var bad []string
	for _, d := range im.Config.RootFS.DiffIDs {
		if !verifyFile(s.LayerPath(d), d) {
			bad = append(bad, d)
		}
	}
	return bad
}

// writeFileAtomic writes via a synced temp file and rename, so a crash
// leaves either the old or the new content.
func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
