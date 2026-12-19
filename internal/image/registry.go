package image

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RegistryConfig is how bacon reaches registries, as Docker's daemon.json
// and /etc/docker/certs.d say for dockerd.
type RegistryConfig struct {
	// Mirrors are URLs of mirrors of Docker Hub, tried in order before it for
	// pulls ("registry-mirrors").
	Mirrors []string
	// Insecure are registries (host[:port]) or networks (CIDR) that are used
	// over HTTP, or over HTTPS without checking the certificate
	// ("insecure-registries"). Loopback addresses are always insecure, as
	// in Docker.
	Insecure []string
	// CertsDir has a directory per registry host[:port] with more CA
	// certificates (*.crt) to trust and a client certificate (client.cert,
	// client.key), as /etc/docker/certs.d. Empty: none.
	CertsDir string
}

var regConfig atomic.Pointer[RegistryConfig]

// SetRegistryConfig sets how registries are reached from now on.
func SetRegistryConfig(c RegistryConfig) {
	for i, m := range c.Mirrors {
		c.Mirrors[i] = strings.TrimSuffix(m, "/")
	}
	regConfig.Store(&c)
	transports.Clear() // certs.d is read again, too
	schemes.Clear()
}

// CurrentRegistryConfig returns what SetRegistryConfig set.
func CurrentRegistryConfig() RegistryConfig {
	if c := regConfig.Load(); c != nil {
		return *c
	}
	return RegistryConfig{}
}

// CheckRegistryConfig reports the first entry that is not valid.
func CheckRegistryConfig(c RegistryConfig) error {
	for _, m := range c.Mirrors {
		u, err := url.Parse(m)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("invalid mirror %q: it must be an http:// or https:// URL", m)
		}
		if p := strings.Trim(u.Path, "/"); p != "" {
			return fmt.Errorf("invalid mirror %q: a mirror cannot have a path", m)
		}
	}
	for _, s := range c.Insecure {
		if strings.Contains(s, "://") {
			return fmt.Errorf("invalid insecure registry %q: give host[:port] or a CIDR, without a scheme", s)
		}
		if strings.Contains(s, "/") {
			if _, _, err := net.ParseCIDR(s); err != nil {
				return fmt.Errorf("invalid insecure registry %q: %v", s, err)
			}
		}
	}
	return nil
}

// loopback is insecure by default, as in Docker.
var loopback = &net.IPNet{IP: net.IPv4(127, 0, 0, 0), Mask: net.CIDRMask(8, 32)}

// Insecure reports whether a registry host[:port] is used without checking
// its certificate, and over HTTP if it has no HTTPS.
func Insecure(host string) bool {
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	if h == "localhost" {
		return true
	}
	ips := []net.IP{}
	if ip := net.ParseIP(h); ip != nil {
		ips = append(ips, ip)
	}
	c := CurrentRegistryConfig()
	resolved := false
	for _, s := range append(c.Insecure, loopback.String()) {
		if !strings.Contains(s, "/") {
			if strings.EqualFold(s, host) {
				return true
			}
			continue
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			continue
		}
		if len(ips) == 0 && !resolved && s != loopback.String() {
			// As in Docker, a name counts with the addresses it has.
			resolved = true
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			addrs, _ := net.DefaultResolver.LookupIPAddr(ctx, h)
			cancel()
			for _, a := range addrs {
				ips = append(ips, a.IP)
			}
		}
		for _, ip := range ips {
			if n.Contains(ip) {
				return true
			}
		}
	}
	return false
}

var (
	transports sync.Map // host -> *http.Transport
	schemes    sync.Map // insecure host -> "http" or "https", as found
)

// dialHook replaces the address that connections go to, for tests.
var dialHook func(addr string) string

// Transport returns how to connect to a registry host[:port]: with the CA
// certificates and client certificate of its directory in
// RegistryConfig.CertsDir, without checking certificates if it is insecure.
func Transport(host string) (*http.Transport, error) {
	if t, ok := transports.Load(host); ok {
		return t.(*http.Transport), nil
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	if dialHook != nil {
		d := &net.Dialer{Timeout: 30 * time.Second}
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, dialHook(addr))
		}
	}
	cfg := &tls.Config{}
	if dir := CurrentRegistryConfig().CertsDir; dir != "" {
		hostDir := filepath.Join(dir, strings.ReplaceAll(host, ":", portSep))
		if _, err := os.Stat(hostDir); err == nil {
			if err := loadCerts(cfg, hostDir); err != nil {
				return nil, fmt.Errorf("certificates for %s: %w", host, err)
			}
		}
	}
	cfg.InsecureSkipVerify = Insecure(host)
	t.TLSClientConfig = cfg
	v, _ := transports.LoadOrStore(host, t)
	return v.(*http.Transport), nil
}

// loadCerts adds the CA certificates (*.crt) and the client certificate
// (client.cert with client.key) of a directory of certs.d.
func loadCerts(cfg *tls.Config, dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		switch {
		case strings.HasSuffix(e.Name(), ".crt"):
			if cfg.RootCAs == nil {
				if cfg.RootCAs, err = x509.SystemCertPool(); err != nil || cfg.RootCAs == nil {
					cfg.RootCAs = x509.NewCertPool()
				}
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if !cfg.RootCAs.AppendCertsFromPEM(b) {
				return fmt.Errorf("%s has no PEM certificate", p)
			}
		case strings.HasSuffix(e.Name(), ".cert"):
			key := strings.TrimSuffix(p, ".cert") + ".key"
			cert, err := tls.LoadX509KeyPair(p, key)
			if err != nil {
				return fmt.Errorf("client certificate %s: %w", p, err)
			}
			cfg.Certificates = append(cfg.Certificates, cert)
		case strings.HasSuffix(e.Name(), ".key"):
			if _, err := os.Stat(strings.TrimSuffix(p, ".key") + ".cert"); err != nil {
				return fmt.Errorf("%s has no matching .cert file", p)
			}
		}
	}
	return nil
}

// portSep stands for ":" in the names of directories of certs.d, which
// Windows does not allow; elsewhere it is ":" as in Docker.
var portSep = func() string {
	if os.PathSeparator == '\\' {
		return "_"
	}
	return ":"
}()

// schemeFor returns how to talk to a registry. An insecure one is tried with
// HTTPS first, as Docker does, and with HTTP if that fails.
func schemeFor(ctx context.Context, host string, t http.RoundTripper) string {
	if !Insecure(host) {
		return "https"
	}
	if s, ok := schemes.Load(host); ok {
		return s.(string)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	s := "http"
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+host+"/v2/", nil)
	if resp, err := (&http.Client{Transport: t}).Do(req); err == nil {
		resp.Body.Close()
		s = "https"
	} else if errors.Is(ctx.Err(), context.Canceled) {
		return "https" // the caller gave up; nothing is known
	}
	schemes.Store(host, s)
	return s
}

// BaseURL returns scheme://host for requests to a registry host, and how to
// connect to it.
func BaseURL(ctx context.Context, host string) (string, *http.Transport, error) {
	t, err := Transport(host)
	if err != nil {
		return "", nil, err
	}
	return schemeFor(ctx, host, t) + "://" + host, t, nil
}

// mirrorsFor returns the mirrors to try before the registry of ref.
func mirrorsFor(ref Ref) []*url.URL {
	if ref.Registry != "registry-1.docker.io" {
		return nil
	}
	var out []*url.URL
	for _, m := range CurrentRegistryConfig().Mirrors {
		if u, err := url.Parse(m); err == nil && u.Host != "" {
			out = append(out, u)
		}
	}
	return out
}

// resolveMirrored is resolve, through the first mirror that has the image,
// else through the registry. A client of a mirror falls back to the registry
// for blobs that the mirror does not give.
func resolveMirrored(ctx context.Context, ref Ref, creds Credentials) (c *client, m *manifest, digest string, rawCfg []byte, cfg Config, err error) {
	for _, u := range mirrorsFor(ref) {
		mref := ref
		mref.Registry = u.Host
		mc := newClient(ctx, mref, creds)
		mc.forceScheme = u.Scheme
		if m, digest, rawCfg, cfg, err = mc.resolve(); err == nil {
			mc.fallback = newClient(ctx, ref, creds)
			return mc, m, digest, rawCfg, cfg, nil
		}
		if ctx.Err() != nil {
			return nil, nil, "", nil, cfg, err
		}
	}
	c = newClient(ctx, ref, creds)
	m, digest, rawCfg, cfg, err = c.resolve()
	return c, m, digest, rawCfg, cfg, err
}
