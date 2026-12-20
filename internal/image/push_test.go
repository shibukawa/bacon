package image

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeRegistry implements the parts of the distribution API that Push uses.
type fakeRegistry struct {
	mu        sync.Mutex
	blobs     map[string][]byte            // digest -> content (shared storage)
	repos     map[string]map[string]bool   // repo -> digests linked
	manifests map[string]map[string][]byte // repo -> tag -> manifest
	uploads   int
	mounts    int
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{blobs: map[string][]byte{}, repos: map[string]map[string]bool{}, manifests: map[string]map[string][]byte{}}
}

func (f *fakeRegistry) link(repo, d string) {
	if f.repos[repo] == nil {
		f.repos[repo] = map[string]bool{}
	}
	f.repos[repo][d] = true
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case strings.Contains(p, "/blobs/uploads/"):
		repo := p[:strings.Index(p, "/blobs/uploads/")]
		switch r.Method {
		case "POST":
			if d := r.URL.Query().Get("mount"); d != "" {
				if f.repos[r.URL.Query().Get("from")][d] {
					f.link(repo, d)
					f.mounts++
					w.WriteHeader(201)
					return
				}
			}
			w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/u1")
			w.WriteHeader(202)
		case "PUT":
			b, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(b)
			d := "sha256:" + hex.EncodeToString(sum[:])
			if d != r.URL.Query().Get("digest") {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"errors":[{"code":"DIGEST_INVALID","message":"provided digest did not match uploaded content"}]}`)
				return
			}
			f.blobs[d] = b
			f.link(repo, d)
			f.uploads++
			w.WriteHeader(201)
		case "DELETE":
			w.WriteHeader(204)
		}
	case strings.Contains(p, "/blobs/"):
		i := strings.Index(p, "/blobs/")
		if f.repos[p[:i]][p[i+len("/blobs/"):]] {
			w.WriteHeader(200)
		} else {
			w.WriteHeader(404)
		}
	case strings.Contains(p, "/manifests/") && r.Method == "PUT":
		i := strings.Index(p, "/manifests/")
		repo, tag := p[:i], p[i+len("/manifests/"):]
		b, _ := io.ReadAll(r.Body)
		var m manifest
		json.Unmarshal(b, &m)
		for _, d := range append(m.Layers, m.Config) {
			if !f.repos[repo][d.Digest] {
				w.WriteHeader(400)
				fmt.Fprintf(w, `{"errors":[{"code":"MANIFEST_BLOB_UNKNOWN","message":"%s"}]}`, d.Digest)
				return
			}
		}
		if f.manifests[repo] == nil {
			f.manifests[repo] = map[string][]byte{}
		}
		f.manifests[repo][tag] = b
		w.WriteHeader(201)
	default:
		w.WriteHeader(404)
	}
}

// testImage stores a one-layer image and returns its record.
func testImage(t *testing.T, s *Store) *Image {
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	tw.WriteHeader(&tar.Header{Name: "hello", Mode: 0o644, Size: 5, Typeflag: tar.TypeReg})
	tw.Write([]byte("hello"))
	tw.Close()
	diff, _, err := s.AddLayer(func(w io.Writer) error { _, err := w.Write(layer.Bytes()); return err })
	if err != nil || diff != Digest(layer.Bytes()) {
		t.Fatalf("AddLayer: %s, %v", diff, err)
	}
	raw := []byte(`{"architecture":"` + Arch + `","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":["` + diff + `"]}}`)
	var cfg Config
	json.Unmarshal(raw, &cfg)
	im := &Image{ID: Digest(raw), Names: []string{"docker.io/library/t:1"}, Config: cfg, RawConfig: raw}
	if err := s.Save(im); err != nil {
		t.Fatal(err)
	}
	// What Save wrote is reformatted, as with real records.
	im, err = s.Lookup("t:1")
	if err != nil {
		t.Fatal(err)
	}
	return im
}

func TestPush(t *testing.T) {
	reg := newFakeRegistry()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := testImage(t, s)

	// The exact config bytes are lost (record pulled by an older version),
	// but the compact form still has the image ID as digest.
	if b, d := s.ConfigBytes(im); d != im.ID || Digest(b) != im.ID {
		t.Fatalf("config digest %s, want %s", d, im.ID)
	}

	res, err := s.Push(context.Background(), im, host+"/a/t:1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reg.uploads != 2 { // layer and config
		t.Fatalf("%d uploads, want 2", reg.uploads)
	}
	if Digest(reg.manifests["a/t"]["1"]) != res.Digest {
		t.Fatalf("manifest digest %s does not match result %s", Digest(reg.manifests["a/t"]["1"]), res.Digest)
	}

	// Again: the compressed layer is remembered and found in the registry.
	var statuses []string
	if _, err := s.Push(context.Background(), im, host+"/a/t:2", nil, func(id, st string, _, _ int64) { statuses = append(statuses, st) }); err != nil {
		t.Fatal(err)
	}
	if reg.uploads != 2 || !strings.Contains(strings.Join(statuses, ","), "Layer already exists") || strings.Contains(strings.Join(statuses, ","), "Pushed") {
		t.Fatalf("second push: %d uploads, statuses %v", reg.uploads, statuses)
	}

	// An image pulled from a/t (with its manifest) pushed to b/t on the
	// same registry: blobs are mounted and the manifest keeps its digest.
	orig := reg.manifests["a/t"]["1"]
	d, err := s.putBlob(orig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.putBlob(im.RawConfig); err != nil {
		t.Fatal(err)
	}
	im.Manifest, im.ManifestDigest, im.ManifestType, im.Source = orig, d, mtManifest, host+"/a/t"
	res, err = s.Push(context.Background(), im, host+"/b/t:1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reg.mounts != 2 || reg.uploads != 2 { // layer and config mounted
		t.Fatalf("mount push: %d mounts, %d uploads", reg.mounts, reg.uploads)
	}
	if res.Digest != d {
		t.Fatalf("manifest digest changed: %s, want %s", res.Digest, d)
	}
}

func TestSaveLoadTar(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := testImage(t, s)
	var buf bytes.Buffer
	if err := s.SaveTar(&buf, []*Image{im}, [][]string{{"t:1"}}); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := s2.LoadTar(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].ID != im.ID || loaded[0].Name != "docker.io/library/t:1" {
		t.Fatalf("loaded %+v", loaded)
	}
	if bad := s2.VerifyImage(&Image{Config: im.Config}); len(bad) != 0 {
		t.Fatalf("bad layers after load: %v", bad)
	}
}
