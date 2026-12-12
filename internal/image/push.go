package image

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	mtDockerConfig   = "application/vnd.docker.container.image.v1+json"
	mtDockerLayerGz  = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	mtOCIConfig      = "application/vnd.oci.image.config.v1+json"
	mtOCILayerGz     = "application/vnd.oci.image.layer.v1.tar+gzip"
	mtOCILayerTar    = "application/vnd.oci.image.layer.v1.tar"
	mtDockerLayerTar = "application/vnd.docker.image.rootfs.diff.tar"
)

// PushResult describes the pushed manifest.
type PushResult struct {
	Tag    string
	Digest string
	Size   int
}

// Push uploads image im to the registry as ref (which must have a tag).
//
// Layers are stored uncompressed, so the compressed blobs a pull fetched
// are gone. If the registry already has them (or can mount them from the
// repository the image came from) the original manifest is pushed as is and
// keeps its digest. Otherwise the missing layers are compressed again with
// gzip and a new manifest refers to them.
//
// progress gets per-layer status messages like Docker's ("Preparing",
// "Pushing", "Pushed", "Layer already exists", "Mounted from ...").
func (s *Store) Push(ctx context.Context, im *Image, refStr string, creds Credentials, progress Progress) (*PushResult, error) {
	if progress == nil {
		progress = func(string, string, int64, int64) {}
	}
	ref := ParseRef(refStr)
	if ref.Digest != "" {
		return nil, errors.New("cannot push to a digest reference")
	}
	c := newClient(ctx, ref, creds)
	cfgBytes, cfgDigest := s.ConfigBytes(im)
	var orig *manifest
	var origBytes []byte // exact original manifest, if known
	if len(im.Manifest) > 0 {
		var m manifest
		if json.Unmarshal(im.Manifest, &m) == nil && len(m.Layers) == len(im.Config.RootFS.DiffIDs) && m.Config.Digest == im.ID {
			orig = &m
			if im.ManifestDigest != "" && cfgDigest == im.ID {
				origBytes, _ = s.Blob(im.ManifestDigest, im.Manifest)
			}
		}
	}
	var from string // repository to mount blobs from (same registry only)
	if orig != nil && im.Source != "" {
		if src := ParseRef(im.Source); src.Registry == ref.Registry && src.Repo != ref.Repo {
			from = src.Repo
			c.scopes = []string{"repository:" + from + ":pull"}
		}
	}
	// Ask for push access up front: uploads with a body cannot be retried
	// after an authentication challenge.
	if err := c.checkPushAccess(); err != nil {
		return nil, err
	}

	layers := make([]descriptor, len(im.Config.RootFS.DiffIDs))
	reused := orig != nil
	for _, diffID := range im.Config.RootFS.DiffIDs {
		progress(shortID(diffID), "Preparing", 0, 0)
	}
	for i, diffID := range im.Config.RootFS.DiffIDs {
		id := shortID(diffID)
		if orig != nil {
			d := orig.Layers[i]
			ok, err := c.blobExists(d.Digest)
			if err != nil {
				return nil, err
			}
			if ok {
				progress(id, "Layer already exists", 0, 0)
				layers[i] = d
				continue
			}
			if from != "" {
				if ok, err := c.mountBlob(d.Digest, from); err != nil {
					return nil, err
				} else if ok {
					progress(id, "Mounted from "+from, 0, 0)
					layers[i] = d
					continue
				}
			}
		}
		reused = false
		d, uploaded, err := s.pushLayer(c, diffID, ociManifest(orig), func(cur, total int64) {
			progress(id, "Pushing", cur, total)
		})
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", id, err)
		}
		layers[i] = d
		if uploaded {
			progress(id, "Pushed", d.Size, d.Size)
		} else {
			progress(id, "Layer already exists", 0, 0)
		}
	}

	// Config.
	if err := c.pushConfig(cfgBytes, cfgDigest, from); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	// Manifest.
	var body []byte
	var mt string
	if reused && origBytes != nil {
		body, mt = origBytes, im.ManifestType
		if mt == "" {
			mt = orig.MediaType
		}
	} else {
		mt = mtManifest
		cfgType := mtDockerConfig
		if ociManifest(orig) {
			mt, cfgType = mtOCIManifest, mtOCIConfig
		}
		type desc struct {
			MediaType string `json:"mediaType"`
			Size      int64  `json:"size"`
			Digest    string `json:"digest"`
		}
		out := struct {
			SchemaVersion int    `json:"schemaVersion"`
			MediaType     string `json:"mediaType"`
			Config        desc   `json:"config"`
			Layers        []desc `json:"layers"`
		}{SchemaVersion: 2, MediaType: mt, Config: desc{cfgType, int64(len(cfgBytes)), cfgDigest}}
		for _, l := range layers {
			out.Layers = append(out.Layers, desc{l.MediaType, l.Size, l.Digest})
		}
		var err error
		if body, err = json.MarshalIndent(out, "", "   "); err != nil {
			return nil, err
		}
	}
	req, _ := http.NewRequest("PUT", c.url("manifests", ref.Tag), bytes.NewReader(body))
	req.Header.Set("Content-Type", mt)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, registryError("manifest", resp)
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if d := resp.Header.Get("Docker-Content-Digest"); d != "" {
		digest = d
	}
	return &PushResult{Tag: ref.Tag, Digest: digest, Size: len(body)}, nil
}

// pushConfig makes the config blob available in the repository: already
// there, mounted from repository from (if not ""), or uploaded.
func (c *client) pushConfig(b []byte, digest, from string) error {
	if ok, err := c.blobExists(digest); err != nil || ok {
		return err
	}
	if from != "" {
		if ok, err := c.mountBlob(digest, from); err != nil || ok {
			return err
		}
	}
	return c.uploadBlob(digest, int64(len(b)), func() io.Reader { return bytes.NewReader(b) })
}

func ociManifest(m *manifest) bool { return m != nil && m.MediaType == mtOCIManifest }

// registryError turns an error response into an error, using the message of
// the registry's JSON error body if there is one.
func registryError(what string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(b, &e) == nil && len(e.Errors) > 0 {
		var msgs []string
		for _, x := range e.Errors {
			msgs = append(msgs, strings.ToLower(x.Code)+": "+x.Message)
		}
		return fmt.Errorf("%s: %s", what, strings.Join(msgs, "; "))
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%s: unauthorized: authentication required", what)
	}
	return fmt.Errorf("%s: %s %s", what, resp.Status, strings.TrimSpace(string(b)))
}

// checkPushAccess starts (and cancels) an upload, which makes the registry
// ask for credentials with push scope if it wants any.
func (c *client) checkPushAccess() error {
	loc, err := c.startUpload()
	if err != nil {
		return err
	}
	req, _ := http.NewRequest("DELETE", loc, nil)
	if resp, err := c.do(req); err == nil {
		resp.Body.Close()
	}
	return nil
}

func (c *client) blobExists(digest string) (bool, error) {
	req, _ := http.NewRequest("HEAD", c.url("blobs", digest), nil)
	resp, err := c.do(req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("blob %s: %s", shortID(digest), resp.Status)
}

// mountBlob asks the registry to link a blob from another repository.
func (c *client) mountBlob(digest, from string) (bool, error) {
	u := c.uploadsURL() + "?" + url.Values{"mount": {digest}, "from": {from}}.Encode()
	req, _ := http.NewRequest("POST", u, nil)
	resp, err := c.do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated:
		return true, nil
	case http.StatusAccepted:
		// The registry started a normal upload instead; drop it.
		if loc, err := c.location(resp); err == nil {
			req, _ := http.NewRequest("DELETE", loc, nil)
			if r, err := c.do(req); err == nil {
				r.Body.Close()
			}
		}
		return false, nil
	}
	return false, registryError("mount", resp)
}

func (c *client) uploadsURL() string {
	return fmt.Sprintf("%s://%s/v2/%s/blobs/uploads/", c.scheme(), c.ref.Registry, c.ref.Repo)
}

// location resolves the upload URL a registry returned.
func (c *client) location(resp *http.Response) (string, error) {
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", errors.New("registry returned no upload location")
	}
	u, err := resp.Request.URL.Parse(loc)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (c *client) startUpload() (string, error) {
	req, _ := http.NewRequest("POST", c.uploadsURL(), nil)
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return "", registryError("upload", resp)
	}
	return c.location(resp)
}

// uploadBlob uploads size bytes from body() as blob digest (monolithic).
func (c *client) uploadBlob(digest string, size int64, body func() io.Reader) error {
	loc, err := c.startUpload()
	if err != nil {
		return err
	}
	u, err := url.Parse(loc)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("digest", digest)
	u.RawQuery = q.Encode()
	req, _ := http.NewRequest("PUT", u.String(), body())
	req.ContentLength = size
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body()), nil }
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return registryError("upload", resp)
	}
	return nil
}

// compressedLayer records the gzip blob made from a layer, so that pushing
// the layer again can check the registry before compressing it.
type compressedLayer struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

func (s *Store) compressedInfoPath(diffID string) string {
	return filepath.Join(s.Root, "blobs", strings.ReplaceAll(diffID, ":", "_")+".gz.json")
}

// pushLayer uploads the local layer diffID gzip-compressed and returns its
// descriptor, and false if the registry had the blob already.
func (s *Store) pushLayer(c *client, diffID string, oci bool, cb func(cur, total int64)) (descriptor, bool, error) {
	mt := mtDockerLayerGz
	if oci {
		mt = mtOCILayerGz
	}
	var info compressedLayer
	if b, err := os.ReadFile(s.compressedInfoPath(diffID)); err == nil && json.Unmarshal(b, &info) == nil {
		if ok, err := c.blobExists(info.Digest); err != nil {
			return descriptor{}, false, err
		} else if ok {
			return descriptor{MediaType: mt, Digest: info.Digest, Size: info.Size}, false, nil
		}
	}
	src, err := os.Open(s.LayerPath(diffID))
	if err != nil {
		return descriptor{}, false, fmt.Errorf("layer data missing: %w", err)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Join(s.Root, "tmp"), "push-*.gz")
	if err != nil {
		return descriptor{}, false, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	zw, _ := gzip.NewWriterLevel(io.MultiWriter(tmp, h), gzip.DefaultCompression)
	if _, err := io.Copy(zw, src); err != nil {
		return descriptor{}, false, err
	}
	if err := zw.Close(); err != nil {
		return descriptor{}, false, err
	}
	size, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		return descriptor{}, false, err
	}
	info = compressedLayer{Digest: "sha256:" + hex.EncodeToString(h.Sum(nil)), Size: size}
	if b, err := json.Marshal(info); err == nil {
		WriteFile(s.compressedInfoPath(diffID), b)
	}
	if ok, err := c.blobExists(info.Digest); err != nil {
		return descriptor{}, false, err
	} else if ok {
		return descriptor{MediaType: mt, Digest: info.Digest, Size: info.Size}, false, nil
	}
	body := func() io.Reader {
		cw := &countWriter{cb: func(n int64) { cb(n, size) }}
		return io.TeeReader(io.NewSectionReader(tmp, 0, size), cw)
	}
	if err := c.uploadBlob(info.Digest, size, body); err != nil {
		return descriptor{}, false, err
	}
	return descriptor{MediaType: mt, Digest: info.Digest, Size: size}, true, nil
}
