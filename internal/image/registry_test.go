package image

import (
	"context"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oneImage serves one image without layers for every name.
func oneImage(asked *[]string) http.Handler {
	cfg := []byte(`{"architecture":"` + Arch + `","os":"linux","config":{"Cmd":["x"]},"rootfs":{"type":"layers","diff_ids":[]}}`)
	dgst := func(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
	man := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"` + dgst(cfg) + `","size":` + fmt.Sprint(len(cfg)) + `},"layers":[]}`)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked != nil {
			*asked = append(*asked, r.URL.Path)
		}
		switch {
		case strings.Contains(r.URL.Path, "/manifests/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", dgst(man))
			w.Write(man)
		case strings.Contains(r.URL.Path, "/blobs/"):
			w.Write(cfg)
		case r.URL.Path == "/v1/search":
			fmt.Fprintf(w, `{"results":[{"name":"%s","star_count":3},{"name":"other"}]}`, r.URL.Query().Get("q"))
		case r.URL.Path != "/v2/":
			w.WriteHeader(404)
		}
	})
}

func setRegistries(t *testing.T, r Registries) {
	t.Helper()
	if err := SetRegistries(r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetRegistries(Registries{}) })
}

func pullFrom(t *testing.T, host string) error {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Pull(host+"/some/app:1", nil)
	return err
}

func TestRegistryTLS(t *testing.T) {
	srv := httptest.NewTLSServer(oneImage(nil))
	defer srv.Close()
	srv.Config.ErrorLog = nil
	host := strings.TrimPrefix(srv.URL, "https://")
	dir := t.TempDir()
	// With the folder of certificates there, even one on this machine is
	// asked with HTTPS.
	hostDir := filepath.Join(dir, strings.Replace(host, ":", "_", 1))
	os.MkdirAll(hostDir, 0o755)
	os.WriteFile(filepath.Join(hostDir, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)

	setRegistries(t, Registries{CertDirs: []string{dir}})
	if err := pullFrom(t, host); err != nil {
		t.Errorf("with its authority: %v", err)
	}
	os.WriteFile(filepath.Join(hostDir, "ca.crt"), []byte("junk"), 0o644)
	setRegistries(t, Registries{CertDirs: []string{dir}})
	if err := pullFrom(t, host); err == nil || !strings.Contains(err.Error(), "ca.crt") {
		t.Errorf("with a broken certificate: %v", err)
	}
	for _, e := range []string{host, "127.0.0.1", "127.0.0.0/8", "https://" + host + "/"} {
		setRegistries(t, Registries{Insecure: []string{e}})
		if err := pullFrom(t, host); err != nil {
			t.Errorf("insecure %s: %v", e, err)
		}
	}
	// An insecure registry may also speak only HTTP.
	plain := httptest.NewServer(oneImage(nil))
	defer plain.Close()
	if err := pullFrom(t, strings.TrimPrefix(plain.URL, "http://")); err != nil {
		t.Errorf("HTTP: %v", err)
	}
}

func TestInsecure(t *testing.T) {
	r := Registries{Insecure: []string{"reg.lan", "other.lan:5000", "10.0.0.0/8"}}
	for host, want := range map[string]bool{
		"reg.lan": true, "REG.lan:99": true, "other.lan:5000": true, "other.lan": false, "10.1.2.3:5000": true, "11.0.0.1": false, "xreg.lan.invalid": false,
	} {
		if r.insecure(host) != want {
			t.Errorf("%s: want %v", host, want)
		}
	}
}

func TestMirror(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(oneImage(&asked))
	defer srv.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	defer down.Close()
	setRegistries(t, Registries{Mirrors: []string{down.URL, srv.URL + "/cache/"}})
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im, err := s.Pull("alpine:3", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(im.Names) != 1 || im.Names[0] != NormalizeName("alpine:3") {
		t.Errorf("names: %v", im.Names)
	}
	if len(asked) == 0 || !strings.HasPrefix(asked[0], "/cache/v2/library/alpine/") {
		t.Errorf("asked the mirror for %v", asked)
	}
	if err := SetRegistries(Registries{Mirrors: []string{"mirror.lan"}}); err == nil {
		t.Error("a mirror without a scheme was taken")
	}
}

func TestSearch(t *testing.T) {
	srv := httptest.NewServer(oneImage(nil))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	for _, term := range []string{"redis", host + "/redis"} {
		if term == "redis" {
			defer func(h string) { searchHost = h }(searchHost)
			searchHost = host
		}
		got, err := Search(context.Background(), term, 1, nil)
		if err != nil || len(got) != 1 || got[0].Name != "redis" || got[0].StarCount != 3 {
			t.Errorf("%s: %+v, %v", term, got, err)
		}
	}
}
