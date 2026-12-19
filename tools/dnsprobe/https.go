//go:build ignore

// HTTPS server for probing how clients treat a local certificate authority.
// It makes a CA whose key stays in memory and writes only the CA certificate
// to -ca, for the trust store. -addr issues a certificate for whatever name
// the client asks for (SNI), also names outside -constrain, to see whether
// clients enforce the name constraint. -wild serves one certificate for
// *.<domain> and <domain>.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	return n
}

func main() {
	addr := flag.String("addr", "127.0.0.2:443", "listen address; a certificate per asked name")
	wild := flag.String("wild", "", "listen address for one wildcard certificate (off if empty)")
	domain := flag.String("domain", "bacon.local", "domain of the wildcard certificate")
	constrain := flag.String("constrain", "bacon.local", "name constraint of the CA: the only DNS domain it may sign (none if empty)")
	caFile := flag.String("ca", "bacon-probe-ca.crt", "where to write the CA certificate")
	days := flag.Int("days", 90, "days a server certificate is valid for")
	flag.Parse()

	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: "bacon probe CA (temporary)", Organization: []string{"bacon probe"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(0, 0, 7),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	if *constrain != "" {
		caTmpl.PermittedDNSDomainsCritical = true
		caTmpl.PermittedDNSDomains = []string{*constrain}
		// A constraint on DNS names says nothing about IP addresses.
		caTmpl.ExcludedIPRanges = []*net.IPNet{
			{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)},
		}
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		log.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	if err := os.WriteFile(*caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		log.Fatal(err)
	}
	log.Printf("CA certificate in %s (constraint %q)", *caFile, *constrain)

	issue := func(names ...string) *tls.Certificate {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: serial(),
			Subject:      pkix.Name{CommonName: names[0]},
			DNSNames:     names,
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.AddDate(0, 0, *days),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}, ca, &key.PublicKey, caKey)
		if err != nil {
			log.Fatal(err)
		}
		return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("https host=%s proto=%s ua=%s", r.Host, r.Proto, r.UserAgent())
		fmt.Fprintf(w, "<title>bacon-probe-tls %s</title>bacon-probe-tls host=%s\n", r.Host, r.Host)
	})
	serve := func(addr string, get func(*tls.ClientHelloInfo) (*tls.Certificate, error)) {
		ln, err := tls.Listen("tcp", addr, &tls.Config{GetCertificate: get})
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("listening %s", addr)
		log.Fatal(http.Serve(ln, handler)) // handshake errors go to the log
	}

	if *wild != "" {
		cert := issue("*."+*domain, *domain)
		go serve(*wild, func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			log.Printf("hello wild sni=%s", h.ServerName)
			return cert, nil
		})
	}
	var mu sync.Mutex
	issued := map[string]*tls.Certificate{}
	serve(*addr, func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		log.Printf("hello sni=%s", h.ServerName)
		if h.ServerName == "" {
			return nil, fmt.Errorf("no server name")
		}
		mu.Lock()
		defer mu.Unlock()
		c := issued[h.ServerName]
		if c == nil {
			c = issue(h.ServerName)
			issued[h.ServerName] = c
		}
		return c, nil
	})
}
