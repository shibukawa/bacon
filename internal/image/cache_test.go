package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// layerImage serves one image with one layer for every name. It returns the
// layer's diff ID.
func layerImage(t *testing.T) (http.Handler, string) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "f", Mode: 0o644, Size: 2})
	tw.Write([]byte("hi"))
	tw.Close()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(raw.Bytes())
	zw.Close()
	dgst := func(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
	diff := dgst(raw.Bytes())
	cfg := []byte(`{"architecture":"` + Arch + `","os":"linux","config":{"Cmd":["x"]},"rootfs":{"type":"layers","diff_ids":["` + diff + `"]}}`)
	man := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",` +
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"` + dgst(cfg) + `","size":` + fmt.Sprint(len(cfg)) + `},` +
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"` + dgst(gz.Bytes()) + `","size":` + fmt.Sprint(gz.Len()) + `}]}`)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", dgst(man))
			w.Write(man)
		case strings.HasSuffix(r.URL.Path, dgst(cfg)):
			w.Write(cfg)
		case strings.HasSuffix(r.URL.Path, dgst(gz.Bytes())):
			w.Write(gz.Bytes())
		case r.URL.Path != "/v2/":
			w.WriteHeader(404)
		}
	}), diff
}

// Pulled layers go to the cache. Once an image made here uses one, it is
// kept with the data: it could not be pulled again.
func TestLayerCache(t *testing.T) {
	h, diff := layerImage(t)
	srv := httptest.NewServer(h)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Cache = t.TempDir()
	for _, d := range []string{"layers", "tmp"} {
		os.MkdirAll(filepath.Join(s.Cache, d), 0o755)
	}
	inRoot, inCache := s.layerIn(s.Root, diff), s.layerIn(s.Cache, diff)
	where := func() string {
		switch {
		case fileExists(inRoot) && fileExists(inCache):
			return "both"
		case fileExists(inRoot):
			return "root"
		case fileExists(inCache):
			return "cache"
		}
		return "none"
	}

	pulled, err := s.Pull(host+"/some/app:1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := where(); w != "cache" || s.LayerPath(diff) != inCache {
		t.Fatalf("pulled into %s", w)
	}
	if f, err := s.OpenLayer(diff); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
	s.SetNames(pulled) // a pulled image stays pulled
	if w := where(); w != "cache" {
		t.Fatalf("after tagging the pulled image: in %s", w)
	}

	// An image made from it (as build and commit do).
	local := &Image{ID: "sha256:" + strings.Repeat("1", 64), Names: []string{"mine:1"}, Config: pulled.Config, RawConfig: pulled.RawConfig}
	if err := s.Save(local); err != nil {
		t.Fatal(err)
	}
	if w := where(); w != "root" || s.LayerPath(diff) != inRoot {
		t.Fatalf("a layer of an image made here is in %s", w)
	}
	if bad := s.VerifyImage(local); len(bad) != 0 {
		t.Fatalf("broken after the move: %v", bad)
	}
	// Pulled again, it stays there.
	if _, err := s.Pull(host+"/some/app:1", nil); err != nil {
		t.Fatal(err)
	}
	if w := where(); w != "root" {
		t.Fatalf("pulled again: in %s", w)
	}

	// Unused layers go wherever they are.
	old := time.Now().Add(-2 * time.Hour)
	other := s.layerIn(s.Cache, "sha256:"+strings.Repeat("2", 64))
	os.WriteFile(other, []byte("x"), 0o644)
	os.Chtimes(other, old, old)
	os.Chtimes(inRoot, old, old)
	s.RemoveUnusedLayers(nil)
	if fileExists(other) {
		t.Error("an unused layer of the cache was kept")
	}
	if !fileExists(inRoot) {
		t.Error("a used layer was removed")
	}
	for _, im := range []*Image{pulled, local} {
		s.Remove(im.ID)
	}
	s.RemoveUnusedLayers(nil)
	if w := where(); w != "none" {
		t.Errorf("unused, the layer is still in %s", w)
	}
}
