package localnames

import (
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Service is a running container that can have names.
type Service struct {
	Name             string // of the container
	Project, Service string // of docker compose
	Port             int    // the container port that its label bacon.port asks for, or 0
	Ports            []Port // published TCP ports
}

// Port is a published TCP port of a container.
type Port struct {
	Container int
	Host      string // address on this machine, like 127.0.0.1:8080
}

// usual are the ports that web servers listen on, the likeliest first.
var usual = []int{80, 8080, 3000, 8000, 5000, 5173, 4200, 8888}

// backend returns the address that requests for the container go to: the
// port its label names, its only published port, the first one that web
// servers usually take, or the lowest.
func (s Service) backend() (string, bool) {
	if len(s.Ports) == 0 {
		return "", false
	}
	if s.Port != 0 {
		for _, p := range s.Ports {
			if p.Container == s.Port {
				return p.Host, true
			}
		}
		return "", false
	}
	for _, want := range usual {
		for _, p := range s.Ports {
			if p.Container == want {
				return p.Host, true
			}
		}
	}
	low := s.Ports[0]
	for _, p := range s.Ports {
		if p.Container < low.Container {
			low = p
		}
	}
	return low.Host, true
}

// Routes returns the addresses by name, without the domain and in lower case.
// A container has its own name, and one of docker compose also
// SERVICE.PROJECT and, if no other container or service is called so,
// SERVICE. Containers without a published TCP port have no name.
func Routes(list []Service) map[string]string {
	out := map[string]string{}
	short := map[string][]string{} // addresses by service name
	for _, s := range list {
		addr, ok := s.backend()
		if !ok {
			continue
		}
		out[strings.ToLower(s.Name)] = addr
		if s.Service != "" && s.Project != "" {
			out[strings.ToLower(s.Service+"."+s.Project)] = addr
			k := strings.ToLower(s.Service)
			short[k] = append(short[k], addr)
		}
	}
	for name, addrs := range short {
		if _, taken := out[name]; !taken && len(addrs) == 1 {
			out[name] = addrs[0]
		}
	}
	return out
}

// Router passes HTTP requests for NAME.bacon.local on to the container NAME.
type Router struct {
	// List returns the running containers. It is asked at most once a second.
	List func() []Service
	// CRL returns the list of revoked certificates of the authority for
	// HTTPS, nil without an authority. It may be nil.
	CRL func() ([]byte, error)

	mu     sync.Mutex
	routes map[string]string
	read   time.Time
}

func (r *Router) lookup() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.routes == nil || time.Since(r.read) > time.Second {
		r.routes, r.read = Routes(r.List()), time.Now()
	}
	return r.routes
}

// hostName returns the name in a Host header without the domain: "" for the
// domain itself, and false for other hosts.
func hostName(host string) (string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == Domain {
		return "", true
	}
	return strings.CutSuffix(host, "."+Domain)
}

// portIn returns the port in a Host header with its colon, or "".
func portIn(host string) string {
	if _, p, err := net.SplitHostPort(host); err == nil {
		if n, err := strconv.ParseUint(p, 10, 16); err == nil {
			return ":" + strconv.FormatUint(n, 10)
		}
	}
	return ""
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name, ok := hostName(req.Host)
	if !ok {
		http.Error(w, "bacon: this address is for names that end in ."+Domain, http.StatusMisdirectedRequest)
		return
	}
	if name == "" && req.URL.Path == crlPath && r.CRL != nil {
		r.serveCRL(w)
		return
	}
	routes := r.lookup()
	addr, ok := routes[name]
	if !ok {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		w.Header().Set("Cache-Control", "no-store")
		if name != "" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, index(name, portIn(req.Host), routes))
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(&url.URL{Scheme: "http", Host: addr})
			p.Out.Host = p.In.Host // programs make their links from it
			p.SetXForwarded()
		},
		FlushInterval: -1, // streams, like events, are passed on at once
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, fmt.Sprintf("bacon: the container %s does not answer on %s: %v", name, addr, err), http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, req)
}

func (r *Router) serveCRL(w http.ResponseWriter) {
	crl, err := r.CRL()
	if err != nil {
		http.Error(w, "bacon: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if crl == nil {
		http.Error(w, "bacon: HTTPS for the names is off", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/pkix-crl")
	w.Write(crl)
}

// index is the page for the domain itself and for names of no container.
// port is that of the page, like ":8080". Names of containers are written as
// text only.
func index(missing, port string, routes map[string]string) string {
	names := make([]string, 0, len(routes))
	for n := range routes {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString(`<!doctype html><meta charset="utf-8"><meta name="color-scheme" content="light dark"><title>bacon</title>` +
		`<style>body{font:14px/1.5 system-ui,sans-serif;margin:32px}code{font-size:13px}</style>`)
	if missing != "" {
		fmt.Fprintf(&b, "<p>No running container answers at <code>%s.%s</code>.</p>", html.EscapeString(missing), Domain)
	}
	if len(names) == 0 {
		b.WriteString("<p>No running container has a published port. Start one with <code>docker run -p 8080:80 …</code> and open <code>http://NAME." + Domain + "/</code>.</p>")
		return b.String()
	}
	b.WriteString("<p>Running containers with a published port:</p><ul>")
	for _, n := range names {
		host := html.EscapeString(n + "." + Domain + port)
		fmt.Fprintf(&b, `<li><a href="http://%s/">%s</a></li>`, host, host)
	}
	b.WriteString("</ul>")
	return b.String()
}

// HostPort joins an address and a port of a published port into the address
// to connect to. A port that is published on all addresses is reached on the
// loopback address.
func HostPort(host string, port int) string {
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	} else if host == "::" {
		host = "::1"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
