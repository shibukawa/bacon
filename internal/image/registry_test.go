package image

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// pullRegistry serves one image for pulls: repo -> manifest, and blobs.
type pullRegistry struct {
	mu        sync.Mutex
	manifests map[string][]byte // "repo:tag"
	blobs     map[string][]byte
	hits      []string
}

func newPullRegistry(t *testing.T, repo string) *pullRegistry {
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	tw.WriteHeader(&tar.Header{Name: "hello", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	tw.Write([]byte("hi"))
	tw.Close()
	cfg := []byte(`{"architecture":"` + Arch + `","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":["` + Digest(layer.Bytes()) + `"]}}`)
	m, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": mtOCIManifest,
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": Digest(cfg), "size": len(cfg)},
		"layers": []any{map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": Digest(layer.Bytes()), "size": layer.Len()}},
	})
	return &pullRegistry{
		manifests: map[string][]byte{repo + ":1": m},
		blobs:     map[string][]byte{Digest(cfg): cfg, Digest(layer.Bytes()): layer.Bytes()},
	}
}

func (f *pullRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits = append(f.hits, r.URL.Path)
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	if i := strings.Index(p, "/manifests/"); i >= 0 {
		if m, ok := f.manifests[p[:i]+":"+p[i+len("/manifests/"):]]; ok {
			w.Header().Set("Content-Type", mtOCIManifest)
			w.Write(m)
			return
		}
	}
	if i := strings.Index(p, "/blobs/"); i >= 0 {
		if b, ok := f.blobs[p[i+len("/blobs/"):]]; ok {
			w.Write(b)
			return
		}
	}
	w.WriteHeader(404)
}

func (f *pullRegistry) requests() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.hits, " ")
}

// fakeHosts makes connections to the given names go to other addresses.
func fakeHosts(t *testing.T, m map[string]string) {
	dialHook = func(addr string) string {
		if a, ok := m[addr]; ok {
			return a
		}
		return addr
	}
	t.Cleanup(func() { dialHook = nil; SetRegistryConfig(RegistryConfig{}) })
}

// tlsServer serves h with a certificate of its own for name, returned in DER.
func tlsServer(t *testing.T, h http.Handler, name string, client *tls.Config) (*httptest.Server, []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	if client != nil {
		srv.TLS.ClientAuth, srv.TLS.ClientCAs = client.ClientAuth, client.ClientCAs
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, der
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func pull(t *testing.T, ref string) error {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err = s.PullWith(ctx, ref, PullOptions{})
	return err
}

// TestRegistryTLS pulls from a registry with a certificate of its own: with
// its CA in certs.d, or as an insecure registry.
func TestRegistryTLS(t *testing.T) {
	reg := newPullRegistry(t, "app")
	host := "reg.test:5000"
	srv, ca := tlsServer(t, reg, "reg.test", nil)
	fakeHosts(t, map[string]string{host: srv.Listener.Addr().String()})
	certs := t.TempDir()

	SetRegistryConfig(RegistryConfig{CertsDir: certs})
	if err := pull(t, host+"/app:1"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("unknown CA: %v", err)
	}
	writePEM(t, filepath.Join(certs, strings.ReplaceAll(host, ":", portSep), "ca.crt"), "CERTIFICATE", ca)
	SetRegistryConfig(RegistryConfig{CertsDir: certs})
	if err := pull(t, host+"/app:1"); err != nil {
		t.Errorf("with the CA in certs.d: %v", err)
	}
	SetRegistryConfig(RegistryConfig{Insecure: []string{host}})
	if err := pull(t, host+"/app:1"); err != nil {
		t.Errorf("insecure: %v", err)
	}
}

// TestRegistryHTTP pulls from a registry without TLS, which must be insecure.
func TestRegistryHTTP(t *testing.T) {
	srv := httptest.NewServer(newPullRegistry(t, "app"))
	defer srv.Close()
	host := "plain.test:5000"
	fakeHosts(t, map[string]string{host: srv.Listener.Addr().String()})
	SetRegistryConfig(RegistryConfig{})
	if err := pull(t, host+"/app:1"); err == nil {
		t.Error("pulled over HTTP from a registry that is not insecure")
	}
	SetRegistryConfig(RegistryConfig{Insecure: []string{"10.0.0.0/8", host}})
	if err := pull(t, host+"/app:1"); err != nil {
		t.Errorf("insecure: %v", err)
	}
	// Loopback addresses are insecure anyway.
	SetRegistryConfig(RegistryConfig{})
	if err := pull(t, srv.Listener.Addr().String()+"/app:1"); err != nil {
		t.Errorf("loopback: %v", err)
	}
}

// TestRegistryMirror pulls Docker Hub images through a mirror, and from Docker
// Hub what the mirror does not have.
func TestRegistryMirror(t *testing.T) {
	hub := newPullRegistry(t, "library/app")
	hubSrv, ca := tlsServer(t, hub, "registry-1.docker.io", nil)
	fakeHosts(t, map[string]string{"registry-1.docker.io:443": hubSrv.Listener.Addr().String()})
	certs := t.TempDir()
	writePEM(t, filepath.Join(certs, "registry-1.docker.io", "ca.crt"), "CERTIFICATE", ca)

	mirror := newPullRegistry(t, "library/app")
	mirSrv := httptest.NewServer(mirror)
	defer mirSrv.Close()
	SetRegistryConfig(RegistryConfig{CertsDir: certs, Mirrors: []string{"http://" + mirSrv.Listener.Addr().String() + "/"}})
	if err := pull(t, "app:1"); err != nil {
		t.Fatal(err)
	}
	if h := hub.requests(); h != "" {
		t.Errorf("docker hub was asked: %s", h)
	}
	if m := mirror.requests(); !strings.Contains(m, "/v2/library/app/manifests/1") {
		t.Errorf("mirror: %s", m)
	}
	// A blob that the mirror lacks comes from Docker Hub.
	mirror.mu.Lock()
	for d := range mirror.blobs {
		if !strings.Contains(string(mirror.blobs[d]), "architecture") {
			delete(mirror.blobs, d)
		}
	}
	mirror.mu.Unlock()
	if err := pull(t, "app:1"); err != nil {
		t.Fatal(err)
	}
	if h := hub.requests(); !strings.Contains(h, "/blobs/") || strings.Contains(h, "/manifests/") {
		t.Errorf("docker hub: %s", h)
	}
	// An image that the mirror does not have.
	hub.mu.Lock()
	hub.manifests["library/other:1"] = hub.manifests["library/app:1"]
	hub.mu.Unlock()
	if err := pull(t, "other:1"); err != nil {
		t.Errorf("fallback to docker hub: %v", err)
	}
	// Other registries are not mirrored.
	if err := pull(t, "ghcr.test:1234/app:1"); err == nil {
		t.Error("pulled from a registry that does not exist")
	}
	if m := mirror.requests(); strings.Contains(m, "ghcr") {
		t.Errorf("mirror asked for another registry: %s", m)
	}
}

// TestRegistryClientCert pulls from a registry that wants a client
// certificate.
func TestRegistryClientCert(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "client"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	host := "mtls.test:5000"
	srv, ca := tlsServer(t, newPullRegistry(t, "app"), "mtls.test", &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool})
	fakeHosts(t, map[string]string{host: srv.Listener.Addr().String()})
	certs := t.TempDir()
	dir := filepath.Join(certs, strings.ReplaceAll(host, ":", portSep))
	writePEM(t, filepath.Join(dir, "ca.crt"), "CERTIFICATE", ca)
	SetRegistryConfig(RegistryConfig{CertsDir: certs})
	if err := pull(t, host+"/app:1"); err == nil {
		t.Error("pulled without a client certificate")
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	writePEM(t, filepath.Join(dir, "client.cert"), "CERTIFICATE", der)
	writePEM(t, filepath.Join(dir, "client.key"), "EC PRIVATE KEY", kb)
	SetRegistryConfig(RegistryConfig{CertsDir: certs})
	if err := pull(t, host+"/app:1"); err != nil {
		t.Errorf("with a client certificate: %v", err)
	}
}

func TestInsecure(t *testing.T) {
	defer SetRegistryConfig(RegistryConfig{})
	SetRegistryConfig(RegistryConfig{Insecure: []string{"myreg:5000", "192.168.0.0/16"}})
	for host, want := range map[string]bool{
		"localhost:5000": true, "127.0.0.1:5000": true, "myreg:5000": true, "myreg": false, "192.168.1.2:80": true,
		"192.169.1.2": false, "registry-1.docker.io": false, "[::1]:5000": false,
	} {
		if got := Insecure(host); got != want {
			t.Errorf("Insecure(%q) = %v", host, got)
		}
	}
	if err := CheckRegistryConfig(RegistryConfig{Mirrors: []string{"mirror.gcr.io"}}); err == nil {
		t.Error("mirror without a scheme")
	}
	if err := CheckRegistryConfig(RegistryConfig{Insecure: []string{"10.0.0.0/33"}}); err == nil {
		t.Error("bad CIDR")
	}
	if err := CheckRegistryConfig(RegistryConfig{Mirrors: []string{"https://mirror.gcr.io/"}, Insecure: []string{"10.0.0.0/8", "r:5000"}}); err != nil {
		t.Error(err)
	}
}
