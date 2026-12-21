// Package image pulls OCI/Docker images from registries and stores their
// layers uncompressed so containers can reference file data in place.
package image

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/shibukawa/bacon/internal/layerfile"
	"github.com/shibukawa/bacon/internal/lockdown"
)

// Arch is the image architecture this build runs (GOARCH naming: arm64, amd64).
const Arch = runtime.GOARCH

// Store is the on-disk image store (see DefaultRoot).
type Store struct {
	Root string
	// Cache is where layers that were pulled are, which can be pulled
	// again (see CacheFor). Root itself in most cases. Layers that an image
	// made here uses are in Root.
	Cache string
	mu    sync.Mutex

	importing atomic.Int32 // pulls and loads writing layers right now
}

func Open(root string) (*Store, error) {
	for _, d := range []string{"layers", "images", "blobs", "containers", "volumes", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return nil, err
		}
	}
	s := &Store{Root: root, Cache: CacheFor(root)}
	if s.cached() {
		// A confined process may not make them, nor see that they are
		// there: it only reads layers.
		os.MkdirAll(filepath.Join(s.Cache, "layers"), 0o755)
		os.MkdirAll(filepath.Join(s.Cache, "tmp"), 0o755)
	}
	return s, nil
}

// HealthConfig is a container health check (HEALTHCHECK). Zero values mean
// "inherit" or "use the default".
type HealthConfig struct {
	Test          []string      `json:"Test,omitempty"`
	Interval      time.Duration `json:"Interval,omitempty"`
	Timeout       time.Duration `json:"Timeout,omitempty"`
	StartPeriod   time.Duration `json:"StartPeriod,omitempty"`
	StartInterval time.Duration `json:"StartInterval,omitempty"`
	Retries       int           `json:"Retries,omitempty"`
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
		Healthcheck  *HealthConfig       `json:"Healthcheck,omitempty"`
		Shell        []string            `json:"Shell,omitempty"`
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
	Digest    string          `json:"digest"` // manifest digest; the ID for locally built images
	// Hidden images were only fetched as a base for a build and are left out
	// of listings until they are pulled by name.
	Hidden bool `json:"hidden,omitempty"`

	// The platform manifest it was pulled with and where from, so that a
	// push can reuse the compressed layer blobs (see Push). The exact bytes
	// of the manifest and the config are kept as blobs (Blob): the JSON
	// fields here are reformatted when the record is saved.
	Manifest       json.RawMessage `json:"manifest,omitempty"`
	ManifestType   string          `json:"manifest_type,omitempty"`
	ManifestDigest string          `json:"manifest_digest,omitempty"`
	Source         string          `json:"source,omitempty"` // registry/repo
}

func (s *Store) blobPath(digest string) string {
	return filepath.Join(s.Root, "blobs", strings.ReplaceAll(digest, ":", "_"))
}

// putBlob keeps an exact copy of a small blob (config, manifest).
func (s *Store) putBlob(b []byte) (string, error) {
	d := Digest(b)
	return d, WriteFile(s.blobPath(d), b)
}

// Blob returns the exact bytes of digest. JSON reformatted by the image
// record (raw) is accepted if it, or its compact form, still matches.
func (s *Store) Blob(digest string, raw []byte) ([]byte, bool) {
	if b, err := os.ReadFile(s.blobPath(digest)); err == nil && Digest(b) == digest {
		return b, true
	}
	if Digest(raw) == digest {
		return raw, true
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil && Digest(buf.Bytes()) == digest {
		return buf.Bytes(), true
	}
	return nil, false
}

// Digest returns the digest of b as registries write it.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// HashDigest returns the digest of what a SHA-256 hash has read.
func HashDigest(h hash.Hash) string { return "sha256:" + hex.EncodeToString(h.Sum(nil)) }

// ConfigBytes returns the image config as stored in registries, and its
// digest: the image ID, unless the original bytes are lost (images pulled
// by older versions), in which case it is the digest of a compact form.
func (s *Store) ConfigBytes(im *Image) ([]byte, string) {
	if b, ok := s.Blob(im.ID, im.RawConfig); ok {
		return b, im.ID
	}
	var buf bytes.Buffer
	if json.Compact(&buf, im.RawConfig) != nil {
		buf.Reset()
		buf.Write(im.RawConfig)
	}
	return buf.Bytes(), Digest(buf.Bytes())
}

// LayerPath returns the file of the layer with a diff ID: its uncompressed
// tar in the blocks of package layerfile, which is what reads it (OpenLayer).
// It is in Root or in Cache; if in neither, the path is Root's.
func (s *Store) LayerPath(diffID string) string {
	p := s.layerIn(s.Root, diffID)
	if s.cached() {
		if _, err := os.Stat(p); err != nil {
			if c := s.layerIn(s.Cache, diffID); fileExists(c) {
				return c
			}
		}
	}
	return p
}

// cached reports whether pulled layers go elsewhere than Root.
func (s *Store) cached() bool { return s.Cache != "" && s.Cache != s.Root }

func (s *Store) layerIn(dir, diffID string) string {
	return filepath.Join(dir, "layers", LayerName(diffID))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// pulledLayerPath is where a pulled layer is written: in the cache, unless
// it is in Root already (an image made here uses it).
func (s *Store) pulledLayerPath(diffID string) string {
	if p := s.layerIn(s.Root, diffID); !s.cached() || fileExists(p) {
		return p
	}
	return s.layerIn(s.Cache, diffID)
}

// keepLayers moves the layers of im that are in the cache to Root: a layer
// of an image made here cannot be pulled again. Called with s.mu held.
func (s *Store) keepLayers(im *Image) error {
	if !s.cached() || im.Source != "" {
		return nil
	}
	for _, d := range im.Config.RootFS.DiffIDs {
		c, p := s.layerIn(s.Cache, d), s.layerIn(s.Root, d)
		if !fileExists(c) || fileExists(p) {
			continue
		}
		if err := os.Rename(c, p); err != nil {
			// On another file system: copy it.
			if err := copyLayer(c, filepath.Join(s.Root, "tmp"), p); err != nil {
				return fmt.Errorf("keeping layer %s: %w", d, err)
			}
		}
	}
	return nil
}

// copyLayer copies the file src to dst, through a file in tmp.
func copyLayer(src, tmpDir, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(tmpDir, "layer-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := io.Copy(tmp, in); err != nil {
		return err
	}
	if err := syncFile(tmp); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return replaceLayer(tmp.Name(), dst)
}

// OpenLayer opens the uncompressed tar of the layer with a diff ID.
func (s *Store) OpenLayer(diffID string) (*layerfile.File, error) {
	return layerfile.Open(s.LayerPath(diffID))
}

// LayerSize returns the size of the uncompressed tar of a layer, which the
// sizes of images count. Its file is smaller.
func (s *Store) LayerSize(diffID string) (int64, error) {
	return layerfile.Size(s.LayerPath(diffID))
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
		if !strings.HasSuffix(e.Name(), ".json") {
			continue // being written
		}
		b, err := os.ReadFile(filepath.Join(s.Root, "images", e.Name()))
		if err != nil {
			continue
		}
		var im Image
		if json.Unmarshal(b, &im) == nil {
			// Records written by older versions lack newer Config fields.
			var cfg Config
			if len(im.RawConfig) > 0 && json.Unmarshal(im.RawConfig, &cfg) == nil {
				im.Config = cfg
			}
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
	if i := strings.Index(ref, "@"); i >= 0 {
		for _, im := range ims {
			if d := ref[i+1:]; im.Digest == d || im.ID == d {
				return im, nil
			}
		}
	}
	return nil, fmt.Errorf("image %q not found", ref)
}

// Visible returns the images to show to users.
func (s *Store) Visible() ([]*Image, error) {
	ims, err := s.Images()
	var out []*Image
	for _, im := range ims {
		if !im.Hidden {
			out = append(out, im)
		}
	}
	return out, err
}

// Save stores im, keeping the names an existing record of the same image
// has (pulling an image again must not drop its other tags). A name
// belongs to one image, so it is removed from other images.
func (s *Store) Save(im *Image) error { return s.save(im, true) }

// SetNames stores im with exactly its names (tag, untag).
func (s *Store) SetNames(im *Image) error { return s.save(im, false) }

func (s *Store) save(im *Image, merge bool) error {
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
			if slices.Contains(im.Names, n) {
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
			if !o.Hidden {
				im.Hidden = false
			}
			for _, n := range o.Names {
				if merge && !slices.Contains(im.Names, n) {
					im.Names = append(im.Names, n)
				}
			}
		}
	}
	if err := s.keepLayers(im); err != nil {
		return err
	}
	b, err := json.MarshalIndent(im, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(s.imagePath(im.ID), b)
}

func (s *Store) Remove(id string) error {
	return os.Remove(s.imagePath(id))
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
	ctx    context.Context
	http   *http.Client // after base
	ref    Ref
	mirror *url.URL // ask this registry instead, or nil
	root   string   // see base
	auth   string   // Authorization header
	creds  Credentials
	scopes []string // token scopes besides the challenge's (cross-repository mounts)

	rawManifest []byte // the platform manifest resolve found
}

// Credentials returns the login for a registry host, or empty strings. An
// empty user with a secret means an OAuth identity token.
type Credentials func(host string) (user, secret string, err error)

func newClient(ctx context.Context, ref Ref, creds Credentials) *client {
	return &client{ctx: ctx, ref: ref, creds: creds}
}

const (
	mtManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	mtManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	mtOCIIndex     = "application/vnd.oci.image.index.v1+json"
	mtOCIManifest  = "application/vnd.oci.image.manifest.v1+json"
)

// base returns the URL of the registry without a slash at the end. Call it
// before the first request; an error is that of all requests.
func (c *client) base() (string, error) {
	if c.root != "" {
		return c.root, nil
	}
	host := c.ref.Registry
	if c.mirror != nil {
		host = c.mirror.Host
	}
	end, err := registryAt(c.ctx, host)
	if err != nil {
		return "", err
	}
	c.http, c.root = end.http, end.scheme+"://"+host
	if c.mirror != nil {
		c.root = strings.TrimSuffix(c.mirror.Scheme+"://"+host+c.mirror.Path, "/")
	}
	return c.root, nil
}

func (c *client) url(kind, ref string) string {
	return fmt.Sprintf("%s/v2/%s/%s/%s", c.root, c.ref.Repo, kind, ref)
}

func (c *client) do(req *http.Request) (*http.Response, error) {
	if c.http == nil {
		return nil, errors.New("image: request before client.base")
	}
	req = req.WithContext(c.ctx)
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	// Authenticate and retry once, also with a token already (pushing needs
	// more scope than pulling). A body can only be sent again with GetBody.
	if resp.StatusCode == http.StatusUnauthorized && (req.Body == nil || req.GetBody != nil) {
		auth := resp.Header.Get("Www-Authenticate")
		resp.Body.Close()
		if err := c.authenticate(auth); err != nil {
			return nil, err
		}
		r2 := req.Clone(req.Context())
		if req.GetBody != nil {
			if r2.Body, err = req.GetBody(); err != nil {
				return nil, err
			}
		}
		r2.Header.Set("Authorization", c.auth)
		return c.http.Do(r2)
	}
	return resp, nil
}

func (c *client) authenticate(hdr string) error {
	var user, secret string
	if c.creds != nil {
		var err error
		if user, secret, err = c.creds(c.ref.Registry); err != nil {
			return fmt.Errorf("credentials for %s: %w", c.ref.Registry, err)
		}
	}
	scheme, rest, _ := strings.Cut(hdr, " ")
	if strings.EqualFold(scheme, "Basic") {
		if user == "" {
			return fmt.Errorf("%w: no basic auth credentials (docker login %s)", ErrUnauthorized, c.ref.Registry)
		}
		c.auth = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+secret))
		return nil
	}
	if !strings.EqualFold(scheme, "Bearer") {
		return fmt.Errorf("authentication required (%q)", hdr)
	}
	params := map[string]string{}
	for _, kv := range splitParams(rest) {
		if i := strings.Index(kv, "="); i > 0 {
			params[kv[:i]] = strings.Trim(kv[i+1:], `"`)
		}
	}
	scopes := append([]string{}, c.scopes...)
	if sc := params["scope"]; sc != "" {
		scopes = append(scopes, strings.Fields(sc)...)
	} else if c.ref.Repo != "" { // not for Login, which asks for none
		scopes = append(scopes, "repository:"+c.ref.Repo+":pull")
	}
	q := url.Values{"service": {params["service"]}, "scope": scopes}
	var req *http.Request
	var err error
	if user == "" && secret != "" {
		q.Del("scope")
		if len(scopes) > 0 {
			q.Set("scope", strings.Join(scopes, " ")) // one form value, space separated
		}
		q.Set("grant_type", "refresh_token")
		q.Set("client_id", "bacon")
		q.Set("refresh_token", secret)
		req, err = http.NewRequestWithContext(c.ctx, "POST", params["realm"], strings.NewReader(q.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	} else {
		sep := "?"
		if strings.Contains(params["realm"], "?") {
			sep = "&"
		}
		req, err = http.NewRequestWithContext(c.ctx, "GET", params["realm"]+sep+q.Encode(), nil)
		if err == nil && user != "" {
			req.SetBasicAuth(user, secret)
		}
	}
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: authentication required (%s)", ErrUnauthorized, resp.Status)
	}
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
	if tok.Token == "" {
		tok.Token = tok.AccessToken
	}
	c.auth = "Bearer " + tok.Token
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
	digest := Digest(b)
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

// PullOptions adjusts PullWith.
type PullOptions struct {
	Progress Progress
	Creds    Credentials
	Hidden   bool // see Image.Hidden
}

// Pull downloads the linux image for the host architecture (Arch) and stores it.
func (s *Store) Pull(refStr string, progress Progress) (*Image, error) {
	return s.PullWith(context.Background(), refStr, PullOptions{Progress: progress})
}

// resolve fetches the manifest and config for Arch. The digest is the one
// the reference points at (the index for multi-platform images).
func (c *client) resolve() (m *manifest, digest string, rawCfg []byte, cfg Config, err error) {
	if _, err = c.base(); err != nil {
		return
	}
	tag := c.ref.Tag
	if c.ref.Digest != "" {
		tag = c.ref.Digest
	}
	m, digest, c.rawManifest, err = c.getManifest(tag)
	if err != nil {
		return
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
			err = fmt.Errorf("%s: no linux/%s image in manifest list", c.ref, Arch)
			return
		}
		if m, _, c.rawManifest, err = c.getManifest(pick); err != nil {
			return
		}
	}
	cfgRC, err := c.blob(m.Config.Digest)
	if err != nil {
		return
	}
	rawCfg, err = io.ReadAll(io.LimitReader(cfgRC, 16<<20))
	cfgRC.Close()
	if err != nil {
		return
	}
	if Digest(rawCfg) != m.Config.Digest {
		err = errors.New("config digest mismatch")
		return
	}
	if err = json.Unmarshal(rawCfg, &cfg); err != nil {
		return
	}
	if cfg.Architecture != "" && cfg.Architecture != Arch {
		err = fmt.Errorf("%s: image architecture %s is not supported (%s only)", c.ref, cfg.Architecture, Arch)
	}
	return
}

// Resolve looks an image up in its registry without downloading layers.
func (s *Store) Resolve(ctx context.Context, refStr string, creds Credentials) (digest string, rawConfig []byte, err error) {
	_, _, digest, rawConfig, _, err = resolveRef(ctx, ParseRef(refStr), creds)
	return
}

// PullWith is Pull with options.
func (s *Store) PullWith(ctx context.Context, refStr string, opt PullOptions) (*Image, error) {
	progress := opt.Progress
	if progress == nil {
		progress = func(string, string, int64, int64) {}
	}
	ref := ParseRef(refStr)
	s.importing.Add(1)
	defer s.importing.Add(-1)
	c, m, digest, rawCfg, cfg, err := resolveRef(ctx, ref, opt.Creds)
	if err != nil {
		return nil, err
	}
	if len(cfg.RootFS.DiffIDs) != len(m.Layers) {
		return nil, errors.New("layer count mismatch between manifest and config")
	}
	var total int64
	for i, l := range m.Layers {
		diffID := cfg.RootFS.DiffIDs[i]
		short := ShortID(l.Digest)
		if size, err := s.LayerSize(diffID); err == nil {
			if verifyFile(s.LayerPath(diffID), diffID) {
				total += size
				progress(short, "Already exists", 0, 0)
				continue
			}
			// Corrupted (e.g. lost writes after a host crash): fetch again.
			os.Remove(s.LayerPath(diffID))
		}
		progress(short, "Pulling fs layer", 0, l.Size)
		downloading := func(cur int64) { progress(short, "Downloading", cur, l.Size) }
		n, err := s.fetchLayer(c, l, diffID, downloading)
		if err != nil && c.mirror != nil && ctx.Err() == nil { // a mirror may lack it
			hub := newClient(ctx, ref, opt.Creds)
			if _, berr := hub.base(); berr == nil {
				n, err = s.fetchLayer(hub, l, diffID, downloading)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", short, err)
		}
		total += n
		progress(short, "Pull complete", l.Size, l.Size)
	}
	im := &Image{
		ID: m.Config.Digest, Names: []string{ref.String()}, Config: cfg,
		RawConfig: rawCfg, Size: total, Created: time.Now(), Digest: digest, Hidden: opt.Hidden,
		Manifest: c.rawManifest, ManifestType: m.MediaType, Source: ref.Registry + "/" + ref.Repo,
	}
	if d, err := s.putBlob(c.rawManifest); err == nil {
		im.ManifestDigest = d
	}
	s.putBlob(rawCfg)
	if ref.Digest != "" || opt.Hidden {
		im.Names = nil
	}
	if err := s.Save(im); err != nil {
		return nil, err
	}
	return im, nil
}

// ShortID returns the first 12 digits of a digest, as lists show it.
func ShortID(d string) string {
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
	dst := s.pulledLayerPath(diffID)
	tmp, err := os.CreateTemp(filepath.Join(filepath.Dir(filepath.Dir(dst)), "tmp"), "layer-*")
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
	lw := layerfile.NewWriter(tmp)
	n, err := io.Copy(io.MultiWriter(lw, diffHash), dec)
	if err != nil {
		return 0, err
	}
	if err := lw.Close(); err != nil {
		return 0, err
	}
	io.Copy(io.Discard, src) // drain trailing bytes for the digest
	if HashDigest(compressedHash) != l.Digest {
		return 0, errors.New("layer digest mismatch")
	}
	if HashDigest(diffHash) != diffID {
		return 0, errors.New("layer diff ID mismatch")
	}
	if err := syncFile(tmp); err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	return n, replaceLayer(tmp.Name(), dst)
}

// AddLayer stores the tar produced by write and returns its diff ID.
func (s *Store) AddLayer(write func(w io.Writer) error) (diffID string, size int64, err error) {
	tmp, err := os.CreateTemp(filepath.Join(s.Root, "tmp"), "layer-*")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	lw := layerfile.NewWriter(tmp)
	bw := bufio.NewWriterSize(io.MultiWriter(lw, h), 1<<20)
	if err := write(bw); err != nil {
		return "", 0, err
	}
	if err := bw.Flush(); err != nil {
		return "", 0, err
	}
	if err := lw.Close(); err != nil {
		return "", 0, err
	}
	size = lw.Size()
	if err := syncFile(tmp); err != nil {
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	diffID = HashDigest(h)
	if old, err := layerfile.Size(s.LayerPath(diffID)); err == nil && old == size {
		return diffID, size, nil // possibly open, so it could not be replaced
	}
	return diffID, size, replaceLayer(tmp.Name(), s.layerIn(s.Root, diffID))
}

// AddLayerIn is AddLayer for a process that may not write to the store
// (a confined build step): the layer goes into dir, as LayerName(diffID),
// for TakeLayer.
func AddLayerIn(dir string, write func(w io.Writer) error) (diffID string, err error) {
	tmp, err := os.CreateTemp(dir, "layer-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	lw := layerfile.NewWriter(tmp)
	bw := bufio.NewWriterSize(io.MultiWriter(lw, h), 1<<20)
	if err := write(bw); err != nil {
		return "", err
	}
	if err := bw.Flush(); err != nil {
		return "", err
	}
	if err := lw.Close(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	diffID = HashDigest(h)
	return diffID, os.Rename(tmp.Name(), filepath.Join(dir, LayerName(diffID)))
}

// layerExt is the end of the names of layers' files. They are not tars,
// and are not named as if tools for tars could open them.
const layerExt = ".baconfs"

// LayerName is the name of layer diffID's file (in the store and for
// AddLayerIn).
func LayerName(diffID string) string { return strings.ReplaceAll(diffID, ":", "_") + layerExt }

// TakeLayer moves layer diffID that AddLayerIn wrote into dir into the
// store. Its contents must have that digest: whoever wrote it is not
// trusted.
func (s *Store) TakeLayer(dir, diffID string) error {
	path := filepath.Join(dir, LayerName(diffID))
	if filepath.Base(path) != LayerName(diffID) || !strings.HasPrefix(diffID, "sha256:") {
		return fmt.Errorf("layer %q: not a digest", diffID)
	}
	if !verifyFile(path, diffID) {
		return fmt.Errorf("layer %s: its contents do not match", diffID)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		return err
	}
	p := s.layerIn(s.Root, diffID)
	size, err := layerfile.Size(path)
	if err != nil {
		return err
	}
	if old, err := layerfile.Size(s.LayerPath(diffID)); err == nil && old == size {
		os.Remove(path) // possibly open, so it could not be replaced
		return nil
	}
	if err := replaceLayer(path, p); err != nil {
		return err
	}
	return lockdown.Inherit(p)
}

// verifyFile checks the sha256 of a layer file's tar against "sha256:<hex>".
func verifyFile(path, digest string) bool {
	f, err := layerfile.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if err := f.Check(h); err != nil {
		return false
	}
	return HashDigest(h) == digest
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
