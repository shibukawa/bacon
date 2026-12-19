package image

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Registries are the settings for registries, as in daemon.json of Docker.
type Registries struct {
	// Insecure are hosts (registry.lan, 192.168.1.5:5000) or networks
	// (192.168.0.0/16) whose certificate is not checked, or that speak
	// only HTTP.
	Insecure []string
	// Mirrors are URLs of registries to ask for images of Docker Hub first.
	Mirrors []string
	// CertDirs have a directory per registry, named HOST[:PORT], with
	// certificates of authorities to trust (*.crt) and those to show to the
	// registry (NAME.cert with NAME.key).
	CertDirs []string
}

var registries atomic.Pointer[Registries]

// SetRegistries sets how this process reaches registries from now on.
func SetRegistries(r Registries) error {
	for _, m := range r.Mirrors {
		if u, err := url.Parse(m); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("registry mirror %q is not a URL like https://mirror.example.com", m)
		}
	}
	registries.Store(&r)
	transports.Clear()
	return nil
}

// RegistrySettings returns what SetRegistries set.
func RegistrySettings() Registries {
	if r := registries.Load(); r != nil {
		return *r
	}
	return Registries{}
}

func hostname(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.Trim(hostport, "[]")
}

// insecure reports whether the registry at host needs no valid certificate.
func (r Registries) insecure(host string) bool {
	name := hostname(host)
	for _, e := range r.Insecure {
		if _, rest, ok := strings.Cut(e, "://"); ok {
			e = rest
		}
		e = strings.TrimSuffix(e, "/")
		if strings.EqualFold(e, host) || strings.EqualFold(e, name) {
			return true
		}
		p, err := netip.ParsePrefix(e)
		if err != nil {
			continue
		}
		if a, err := netip.ParseAddr(name); err == nil {
			if p.Contains(a.Unmap()) {
				return true
			}
			continue
		}
		ips, _ := net.LookupIP(name)
		for _, ip := range ips {
			if a, ok := netip.AddrFromSlice(ip); ok && p.Contains(a.Unmap()) {
				return true
			}
		}
	}
	return false
}

// registryEnd is how to reach a registry.
type registryEnd struct {
	scheme string
	http   *http.Client
}

var transports sync.Map // host -> *registryEnd

const probeTimeout = 10 * time.Second

// registryAt finds out how to reach the registry at host. Like Docker it
// uses HTTP only on this machine and, where HTTPS fails, for registries that
// are set as insecure.
func registryAt(ctx context.Context, host string) (*registryEnd, error) {
	if e, ok := transports.Load(host); ok {
		return e.(*registryEnd), nil
	}
	r := RegistrySettings()
	tc, err := r.tlsConfig(host)
	if err != nil {
		return nil, err
	}
	e := &registryEnd{scheme: "https", http: &http.Client{}}
	insecure := r.insecure(host)
	if tc != nil || insecure {
		if tc == nil {
			tc = &tls.Config{}
		}
		tc.InsecureSkipVerify = insecure
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = tc
		e.http.Transport = t
	}
	switch name := hostname(host); {
	case insecure:
		pctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(pctx, "GET", "https://"+host+"/v2/", nil)
		if err != nil {
			return nil, err
		}
		res, err := e.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			e.scheme = "http"
			return e, nil // not kept: perhaps it was only down
		} else {
			res.Body.Close()
		}
	case tc == nil && (name == "localhost" || strings.HasPrefix(name, "127.")):
		e.scheme = "http"
	}
	transports.Store(host, e)
	return e, nil
}

// tlsConfig reads the certificates for host; nil if there are none.
func (r Registries) tlsConfig(host string) (*tls.Config, error) {
	names := []string{host}
	if h, port, err := net.SplitHostPort(host); err == nil {
		names = append(names, h+"_"+port) // a colon cannot be in names of files on Windows
	}
	if host == "registry-1.docker.io" {
		names = append(names, "docker.io")
	}
	var c *tls.Config
	for _, dir := range r.CertDirs {
		for _, n := range names {
			ents, err := os.ReadDir(filepath.Join(dir, n))
			if err != nil {
				continue
			}
			for _, e := range ents {
				p := filepath.Join(dir, n, e.Name())
				if c == nil {
					c = &tls.Config{}
				}
				switch filepath.Ext(p) {
				case ".crt":
					b, err := os.ReadFile(p)
					if err != nil {
						return nil, err
					}
					if c.RootCAs == nil {
						if c.RootCAs, err = x509.SystemCertPool(); err != nil {
							c.RootCAs = x509.NewCertPool()
						}
					}
					if !c.RootCAs.AppendCertsFromPEM(b) {
						return nil, fmt.Errorf("%s has no certificate in PEM form", p)
					}
				case ".cert":
					cert, err := tls.LoadX509KeyPair(p, strings.TrimSuffix(p, ".cert")+".key")
					if err != nil {
						return nil, fmt.Errorf("client certificate %s: %w", p, err)
					}
					c.Certificates = append(c.Certificates, cert)
				}
			}
		}
	}
	return c, nil
}

// resolveRef asks the registry for an image, or first its mirrors. It
// returns the client of the one that answered.
func resolveRef(ctx context.Context, ref Ref, creds Credentials) (c *client, m *manifest, digest string, rawCfg []byte, cfg Config, err error) {
	if ref.Registry == "registry-1.docker.io" {
		for _, base := range RegistrySettings().Mirrors {
			u, err := url.Parse(base)
			if err != nil {
				continue
			}
			c := newClient(ctx, ref, nil) // the login is for Docker Hub
			c.mirror = u
			if m, digest, rawCfg, cfg, err := c.resolve(); err == nil {
				return c, m, digest, rawCfg, cfg, nil
			}
			if ctx.Err() != nil {
				return nil, nil, "", nil, cfg, ctx.Err()
			}
		}
	}
	c = newClient(ctx, ref, creds)
	m, digest, rawCfg, cfg, err = c.resolve()
	return c, m, digest, rawCfg, cfg, err
}

// SearchResult is an image that a search found, as the Docker API has it.
type SearchResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	StarCount   int    `json:"star_count"`
	IsOfficial  bool   `json:"is_official"`
	IsAutomated bool   `json:"is_automated"`
}

// searchHost searches Docker Hub; tests change it.
var searchHost = "index.docker.io"

// Search looks for images on Docker Hub, or for HOST/TERM on that registry,
// if it has the search of old registries.
func Search(ctx context.Context, term string, limit int, creds Credentials) ([]SearchResult, error) {
	host := searchHost
	if first, rest, ok := strings.Cut(term, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		if host, term = first, rest; host == "docker.io" {
			host = searchHost
		}
	}
	end, err := registryAt(ctx, host)
	if err != nil {
		return nil, err
	}
	q := url.Values{"q": {term}, "n": {strconv.Itoa(limit)}}
	req, err := http.NewRequestWithContext(ctx, "GET", end.scheme+"://"+host+"/v1/search?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if creds != nil {
		if user, secret, err := creds(host); err == nil && user != "" {
			req.SetBasicAuth(user, secret)
		}
	}
	res, err := end.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("search %s: %w", host, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("search %s: %s", host, res.Status)
	}
	var out struct{ Results []SearchResult }
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&out); err != nil {
		return nil, errors.New("search " + host + ": the answer is not of a search")
	}
	if out.Results == nil {
		out.Results = []SearchResult{}
	}
	return slices.Clip(out.Results[:min(len(out.Results), limit)]), nil
}
