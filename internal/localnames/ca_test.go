package localnames

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCA(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "names")
	if ca, err := OpenCA(dir, false); ca != nil || err != nil {
		t.Fatal("an authority out of nothing:", ca, err)
	}
	ca, err := OpenCA(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	again, err := OpenCA(dir, true)
	if err != nil || string(again.DER) != string(ca.DER) || again.File != ca.File {
		t.Fatal("the authority was not kept:", err)
	}
	if b, _ := os.ReadFile(ca.File); !strings.HasPrefix(string(b), "-----BEGIN CERTIFICATE-----") {
		t.Errorf("certificate file %q", b)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	verify := func(c *x509.Certificate, name string) error {
		_, err := c.Verify(x509.VerifyOptions{Roots: pool, DNSName: name, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
		return err
	}

	for _, name := range []string{"web.bacon.local", "web.shop.bacon.local", "bacon.local"} {
		got, err := again.Certificate(&tls.ClientHelloInfo{ServerName: strings.ToUpper(name) + "."})
		if err != nil {
			t.Fatal(name, err)
		}
		if err := verify(got.Leaf, name); err != nil {
			t.Error(name, err)
		}
		if left := time.Until(got.Leaf.NotAfter); left < 80*24*time.Hour || left > 91*24*time.Hour {
			t.Error(name, "is valid for", left)
		}
		if same, _ := again.Certificate(&tls.ClientHelloInfo{ServerName: name}); same != got {
			t.Error(name, "was signed twice")
		}
	}
	for _, name := range []string{"", "example.com", "bacon.local.example.com", "notbacon.local", "127.0.0.1"} {
		if got, err := ca.Certificate(&tls.ClientHelloInfo{ServerName: name}); err == nil {
			t.Errorf("a certificate for %q: %v", name, got.Leaf.DNSNames)
		}
	}

	// Whoever has the key still cannot sign for other sites or addresses.
	forge := func(tmpl *x509.Certificate) *x509.Certificate {
		tmpl.SerialNumber, tmpl.NotBefore, tmpl.NotAfter = serial(), time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &ca.key.PublicKey, ca.key)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		return c
	}
	if err := verify(forge(&x509.Certificate{Subject: pkix.Name{CommonName: "bank"}, DNSNames: []string{"bank.example"}}), "bank.example"); err == nil {
		t.Error("the authority signs for other sites")
	}
	if err := verify(forge(&x509.Certificate{DNSNames: []string{"ok.bacon.local"}, IPAddresses: []net.IP{net.IPv4(192, 168, 1, 1)}}), "ok.bacon.local"); err == nil {
		t.Error("the authority signs for IP addresses")
	}
	if err := verify(forge(&x509.Certificate{DNSNames: []string{"sub.bacon.local"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}), "sub.bacon.local"); err != nil {
		t.Log("a certificate below the domain:", err) // fine either way
	}

	// A key and a certificate that do not belong together, and damage.
	other, err := OpenCA(filepath.Join(t.TempDir(), "other"), true)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(other.File)
	os.WriteFile(ca.File, b, 0o644)
	if _, err := OpenCA(dir, true); err == nil || !strings.Contains(err.Error(), "do not belong together") {
		t.Error("a certificate of another key:", err)
	}
	os.WriteFile(ca.File, []byte("nothing"), 0o644)
	if _, err := OpenCA(dir, true); err == nil {
		t.Error("a damaged certificate was read")
	}
	if err := RemoveCA(dir); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCA(dir); err != nil {
		t.Error("removing twice:", err)
	}
	if ca, err := OpenCA(dir, false); ca != nil || err != nil {
		t.Error("the authority is still there:", err)
	}
}

// get asks the router at addr for https://name/ and trusts only ca.
func get(ca *CA, addr, name string) (string, error) {
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
	res, err := c.Get("https://" + name + "/")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.Proto + " " + string(b), nil
}

func TestHTTPS(t *testing.T) {
	ca, err := OpenCA(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	backend := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "for "+r.Host+" by "+r.Header.Get("X-Forwarded-Proto"))
	})}
	bl, _ := net.Listen("tcp", "127.0.0.1:0")
	go backend.Serve(bl)
	defer backend.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: ca.Certificate})
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: &Router{List: func() []Service {
		return []Service{{Name: "web", Project: "shop", Service: "web", Ports: []Port{{80, bl.Addr().String()}}}}
	}}}
	go srv.Serve(ln)
	defer srv.Close()
	for _, name := range []string{"web.bacon.local", "web.shop.bacon.local"} {
		if got, err := get(ca, ln.Addr().String(), name); err != nil || !strings.HasSuffix(got, "for "+name+" by https") {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if got, err := get(ca, ln.Addr().String(), "example.com"); err == nil {
		t.Error("another site answered:", got)
	}
}

// TestCRL checks the empty list of revoked certificates that the router
// serves at the domain itself, and that the certificates say where it is.
func TestCRL(t *testing.T) {
	ca, err := OpenCA(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	r := &Router{List: func() []Service { return nil }, CRL: ca.CRL}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "http://"+Domain+crlPath, nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/pkix-crl" {
		t.Fatal(w.Code, w.Header(), w.Body)
	}
	crl, err := x509.ParseRevocationList(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if err := crl.CheckSignatureFrom(ca.cert); err != nil {
		t.Error("not signed by the authority:", err)
	}
	if len(crl.RevokedCertificateEntries) != 0 || !crl.NextUpdate.After(time.Now()) {
		t.Errorf("%d revoked, next update %v", len(crl.RevokedCertificateEntries), crl.NextUpdate)
	}

	// Without an authority there is no list.
	r.CRL = func() ([]byte, error) { return nil, nil }
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "http://"+Domain+crlPath, nil))
	if w.Code != 404 {
		t.Error("a list without an authority:", w.Code)
	}

	leaf, err := ca.Certificate(&tls.ClientHelloInfo{ServerName: "web." + Domain})
	if err != nil {
		t.Fatal(err)
	}
	if got := leaf.Leaf.CRLDistributionPoints; crlURL == "" && len(got) != 0 || crlURL != "" && (len(got) != 1 || got[0] != crlURL) {
		t.Errorf("distribution points %q, want %q", got, crlURL)
	}
}
