package localnames

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/hostos"
)

// For HTTPS the router needs certificates that browsers accept. No public
// authority signs names of a private domain, so bacon has an authority of its
// own, which the user lets the system trust. Its key is a file of the user:
// every program of the user can read it. The certificate therefore says that
// the authority may only sign names below Domain (name constraints), so that
// a stolen key is of no use against other sites.

const (
	caKeyFile  = "ca-key.pem"   // only the user can read it
	caCertFile = "bacon-ca.crt" // for programs that do not use the system's certificates
	leafDays   = 90
	renewDays  = 30 // a certificate with less left is made again

	crlPath = "/ca.crl" // of the router, for the domain itself
	crlDays = 7         // how long clients may keep the list
)

// CA signs certificates for names below Domain.
type CA struct {
	DER  []byte // the certificate of the authority
	File string // the same as a PEM file

	cert *x509.Certificate
	key  *ecdsa.PrivateKey

	mu      sync.Mutex
	leafKey *ecdsa.PrivateKey
	issued  map[string]*tls.Certificate
	crl     []byte
	crlNext time.Time
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	return n
}

func newCA() (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "bacon local CA for " + host, Organization: []string{"bacon"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		// Only names below the domain, and no IP addresses: a constraint on
		// names alone says nothing about those.
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{Domain},
		ExcludedIPRanges: []*net.IPNet{
			{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)},
		},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &CA{DER: der, cert: cert, key: key}, nil
}

// OpenCA reads the authority kept in dir. If there is none it makes one with
// create, and returns nil without.
func OpenCA(dir string, create bool) (*CA, error) {
	keyPath, certPath := filepath.Join(dir, caKeyFile), filepath.Join(dir, caCertFile)
	keyPEM, err := os.ReadFile(keyPath)
	if err == nil {
		certPEM, err := os.ReadFile(certPath)
		if err != nil {
			return nil, err
		}
		kb, _ := pem.Decode(keyPEM)
		cb, _ := pem.Decode(certPEM)
		if kb == nil || cb == nil {
			return nil, errors.New("the files of the certificate authority in " + dir + " are damaged")
		}
		key, err := x509.ParseECPrivateKey(kb.Bytes)
		if err != nil {
			return nil, err
		}
		cert, err := x509.ParseCertificate(cb.Bytes)
		if err != nil {
			return nil, err
		}
		if !key.PublicKey.Equal(cert.PublicKey) {
			return nil, errors.New("the key and the certificate of the authority in " + dir + " do not belong together")
		}
		return &CA{DER: cb.Bytes, File: certPath, cert: cert, key: key}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if !create {
		return nil, nil
	}
	ca, err := newCA()
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalECPrivateKey(ca.key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// The certificate first: a key without it would be taken for damage.
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.DER}), 0o644); err != nil {
		return nil, err
	}
	if err := hostos.WritePrivate(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})); err != nil {
		return nil, err
	}
	ca.File = certPath
	return ca, nil
}

// RemoveCA deletes the authority kept in dir, the key first.
func RemoveCA(dir string) error {
	err := os.Remove(filepath.Join(dir, caKeyFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(filepath.Join(dir, caCertFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Certificate returns the certificate for the name that a client asks for,
// made when it is first asked for. It is for tls.Config.GetCertificate.
// One certificate for *.bacon.local would not do: it does not cover names with
// two parts like web.shop.bacon.local.
func (c *CA) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
	if !under(name, Domain) {
		return nil, fmt.Errorf("bacon has no certificate for %q", hello.ServerName)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if got := c.issued[name]; got != nil && got.Leaf.NotAfter.After(now.AddDate(0, 0, renewDays)) {
		return got, nil
	}
	if len(c.issued) >= 1000 { // names come from whoever connects
		c.issued = nil
	}
	if c.leafKey == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		c.leafKey = k
	}
	notAfter := now.AddDate(0, 0, leafDays)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if crlURL != "" {
		tmpl.CRLDistributionPoints = []string{crlURL}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &c.leafKey.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	got := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: c.leafKey, Leaf: leaf}
	if c.issued == nil {
		c.issued = map[string]*tls.Certificate{}
	}
	c.issued[name] = got
	return got, nil
}

// CRL returns the list of revoked certificates, which is empty: bacon never
// revokes one, as its key stays where the authority's is. Some clients do
// not accept a certificate whose revocation they cannot check.
func (c *CA) CRL() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.crl != nil && c.crlNext.After(now.AddDate(0, 0, 1)) {
		return c.crl, nil
	}
	next := now.AddDate(0, 0, crlDays)
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(now.Unix()),
		ThisUpdate: now.Add(-time.Hour),
		NextUpdate: next,
	}, c.cert, c.key)
	if err != nil {
		return nil, err
	}
	c.crl, c.crlNext = der, next
	return der, nil
}
