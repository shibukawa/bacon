package api

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

// privateRegistry serves one image to the user "me" with password "pw".
func privateRegistry(t *testing.T) *httptest.Server {
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	tw.WriteHeader(&tar.Header{Name: "base", Mode: 0o644, Typeflag: tar.TypeReg})
	tw.Close()
	cfg := []byte(`{"architecture":"` + image.Arch + `","os":"linux","config":{"Env":["FROM=private"]},"rootfs":{"type":"layers","diff_ids":["` + image.Digest(layer.Bytes()) + `"]}}`)
	man, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": image.Digest(cfg), "size": len(cfg)},
		"layers": []any{map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": image.Digest(layer.Bytes()), "size": layer.Len()}},
	})
	blobs := map[string][]byte{image.Digest(cfg): cfg, image.Digest(layer.Bytes()): layer.Bytes()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "me" || p != "pw" {
			w.Header().Set("Www-Authenticate", `Basic realm="private"`)
			w.WriteHeader(401)
			return
		}
		switch p := r.URL.Path; {
		case p == "/v2/":
		case strings.HasPrefix(p, "/v2/base/manifests/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Write(man)
		case strings.HasPrefix(p, "/v2/base/blobs/"):
			if b, ok := blobs[strings.TrimPrefix(p, "/v2/base/blobs/")]; ok {
				w.Write(b)
				return
			}
			w.WriteHeader(404)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func contextTar(files map[string]string) *bytes.Buffer {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for name, data := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})
		tw.Write([]byte(data))
	}
	tw.Close()
	return &b
}

// TestClassicBuildRegistryConfig builds FROM an image of a registry that
// wants a login, which the classic builder gets in X-Registry-Config.
func TestClassicBuildRegistryConfig(t *testing.T) {
	reg := privateRegistry(t)
	host := strings.TrimPrefix(reg.URL, "http://")
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	build := func(header string) string {
		ctx := contextTar(map[string]string{"Dockerfile": "FROM " + host + "/base:1\nLABEL built=yes\n"})
		req := httptest.NewRequest("POST", "http://localhost/v1.47/build?t=out:1", ctx)
		if header != "" {
			req.Header.Set("X-Registry-Config", header)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w.Body.String()
	}
	if out := build(""); !strings.Contains(out, "error") {
		t.Errorf("built without a login: %s", out)
	}
	auths, _ := json.Marshal(map[string]any{
		"https://index.docker.io/v1/": map[string]string{"username": "hub", "password": "x"},
		host:                          map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("me:pw"))},
	})
	if out := build(base64.URLEncoding.EncodeToString(auths)); strings.Contains(out, `"error"`) || !strings.Contains(out, "Successfully tagged out:1") {
		t.Fatalf("build: %s", out)
	}
	im, err := store.Lookup("out:1")
	if err != nil || im.Config.Config.Labels["built"] != "yes" || len(im.Config.Config.Env) == 0 || im.Config.Config.Env[0] != "FROM=private" {
		t.Errorf("image: %+v %v", im, err)
	}
	if out := build("!!!"); !strings.Contains(out, "X-Registry-Config") {
		t.Errorf("invalid header: %s", out)
	}
}
