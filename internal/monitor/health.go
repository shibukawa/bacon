package monitor

import (
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/api"
)

// Requests of health checks come all the time and say little, so the page
// leaves their traces out unless it is asked for them. This file decides what
// such a request is, also for sights, which have no spans yet. One that is taken for a health check by mistake is hidden,
// so only clear cases count:
//
//   - The request that started the trace, or each of them, asks for a path that
//     is only used for health checks, or for the health service of gRPC. What
//     it caused belongs to it. A health check that some other request caused is
//     a part of that request.
//   - It is the request of the container's own HEALTHCHECK: it came from the
//     container itself while the check ran, and for a URL in its command.

// healthPaths are the paths without a slash at the end.
var healthPaths = map[string]bool{}

func init() {
	for _, p := range []string{"/health", "/api/health", "/actuator/health"} {
		healthPaths[p] = true
		for _, kind := range []string{"live", "ready", "startup", "liveness", "readiness"} {
			healthPaths[p+"/"+kind] = true
		}
	}
	for _, p := range []string{"/healthcheck", "/health-check", "/health_check", "/_health"} {
		healthPaths[p] = true
	}
}

const grpcHealth = "grpc.health.v1.Health"

// healthPath reports whether a path is clearly one of health checks. The names
// with a z can be anywhere, and can have parts, like /readyz/etcd of Kubernetes.
func healthPath(p string) bool {
	if healthPaths[cleanPath(p)] || strings.HasPrefix(p, "/"+grpcHealth+"/") {
		return true
	}
	for s := range strings.SplitSeq(p, "/") {
		if s == "healthz" || s == "livez" || s == "readyz" {
			return true
		}
	}
	return false
}

func cleanPath(p string) string {
	if p = strings.TrimRight(p, "/"); p == "" {
		return "/"
	}
	return p
}

// asks returns what an HTTP request is for. Both are "" if it is not known.
func (r *record) asks() (method, path string) {
	method = r.attr("http.request.method", "http.method")
	path = r.attr("url.path", "http.target")
	if path == "" {
		if u, err := url.Parse(r.attr("url.full", "http.url")); err == nil && u.Host != "" {
			path = cleanPath(u.Path)
		}
	}
	if path == "" {
		path = r.attr("http.route")
	}
	// Names are like "GET /healthz", or only one of the two.
	first, rest, two := strings.Cut(r.Name, " ")
	named := slices.Contains([]string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}, first)
	if named && method == "" {
		method = first
	}
	if !two {
		rest = r.Name
	}
	if path == "" && (named || !two) && strings.HasPrefix(rest, "/") {
		path = rest
	}
	path, _, _ = strings.Cut(path, "?")
	return method, path
}

func reads(method string) bool { return method == "" || method == "GET" || method == "HEAD" }

// asksHealth reports whether a request for a path is clearly for a health check.
func asksHealth(method, path string) bool {
	return healthPath(path) && (reads(method) || strings.HasPrefix(path, "/"+grpcHealth+"/"))
}

// healthCheck reports whether a request is clearly for a health check by its name.
func (r *record) healthCheck() bool {
	if r.Kind != "server" && r.Kind != "client" {
		return false
	}
	if r.attr("rpc.service") == grpcHealth || strings.HasPrefix(strings.TrimPrefix(r.attr("rpc.method"), "/"), grpcHealth+"/") ||
		strings.HasPrefix(strings.TrimPrefix(r.Name, "/"), grpcHealth+"/") {
		return true
	}
	return asksHealth(r.asks())
}

// refused reports whether the answer was an error that SDKs do not mark as one
// at the side of the server, such as 404.
func (r *record) refused() bool {
	code, _ := strconv.Atoi(r.attr("http.response.status_code", "http.status_code"))
	return code >= 400
}

// health reports whether a trace is of a health check, and whether that went
// wrong.
func (t *trace) health() (is, failed bool) {
	for _, r := range t.spans {
		if t.spans[r.Parent] == nil { // it started the trace, as far as that is known
			if r.ID != t.checked && !r.healthCheck() {
				return false, false
			}
			is = true
			failed = failed || r.refused()
		}
		failed = failed || r.Error
	}
	return is, is && failed
}

// probing is a run of the health check of a container.
type probing struct {
	start, end int64    // Unix ns
	paths      []string // that it asks the container for
}

const (
	maxProbings  = 100                          // kept for a container, for spans that come late
	probingSlack = int64(10 * time.Millisecond) // the clocks of the host and the container differ
	probingAge   = int64(time.Hour)             // after which a container is taken for gone
)

// caused reports whether a span is the request of a health check that ran in
// the same container.
func (p *probing) caused(r *record) bool {
	if r.Kind != "server" || r.Parent != "" || r.Start < p.start-probingSlack || r.Start > p.end+probingSlack {
		return false
	}
	from, err := netip.ParseAddr(strings.Trim(r.attr("network.peer.address", "net.sock.peer.addr", "net.peer.ip", "client.address", "http.client_ip"), "[]"))
	if err != nil || !from.Unmap().IsLoopback() {
		return false
	}
	method, path := r.asks()
	return reads(method) && slices.Contains(p.paths, cleanPath(path))
}

// ownURL finds URLs of the container itself in the command of its check. curl
// and wget do not need the scheme.
var ownURL = regexp.MustCompile(`(^|[\s'"=(])(https?://)?(localhost|127\.0\.0\.1|\[::1\]|0\.0\.0\.0)([\w.-]*)(:[^/\s'"]+)?(/[^\s'"|;&)>]*)?`)

// checkPaths returns the paths that a check asks its container for.
func checkPaths(command string) (out []string) {
	for _, m := range ownURL.FindAllStringSubmatch(command, -1) {
		scheme, more, port := m[2], m[4], m[5]
		path, _, _ := strings.Cut(m[6], "?")
		path, _, _ = strings.Cut(path, "#")
		if more != "" || scheme+port+m[6] == "" || strings.ContainsAny(path, "$`\\") {
			continue // another host, not a URL, or only the shell knows the path
		}
		if p := cleanPath(path); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// checked is api.Daemon.OnCheck.
func (s *Server) checked(c *api.Ctr, start, end time.Time) {
	if paths := checkPaths(c.HealthCommand()); len(paths) > 0 {
		s.traces.probed(c.ID, probing{start.UnixNano(), end.UnixNano(), paths})
	}
}

// probed marks the request of a check that has just ended, and keeps the check
// for spans that are still to come.
func (t *traces) probed(id string, p probing) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, l := range t.probings {
		if l[len(l)-1].end < p.end-probingAge {
			delete(t.probings, id)
		}
	}
	l := append(t.probings[id], p)
	if len(l) > maxProbings {
		l = slices.Delete(l, 0, 1)
	}
	t.probings[id] = l
	for e := t.order.Back(); e != nil; e = e.Prev() {
		tr := e.Value.(*trace)
		if tr.came.UnixNano() < p.start-probingSlack {
			break
		}
		for _, r := range tr.spans {
			if r.from.ID == id && p.caused(r) {
				t.version++
				tr.checked, tr.sum, tr.changed = r.ID, nil, t.version
			}
		}
	}
}

// ofCheck reports whether a new span is the request of a check that has ended.
func (t *traces) ofCheck(r *record) bool {
	return slices.ContainsFunc(t.probings[r.from.ID], func(p probing) bool { return p.caused(r) })
}

// leftOut says which health checks the page does not show.
type leftOut struct {
	Count  int
	Failed int
	Last   *Summary `json:",omitempty"` // of the failed ones
}

func (l *leftOut) add(s *Summary) {
	l.Count++
	if s.Failed {
		l.Failed++
		if l.Last == nil || s.Start > l.Last.Start {
			l.Last = s
		}
	}
}

func showHealth(r *http.Request) bool { return r.URL.Query().Get("health") == "1" }

// health sends the health check of a container, or null if it has none.
func (s *Server) health(w http.ResponseWriter, r *http.Request, c *api.Ctr) error {
	return reply(w, c.HealthInfo())
}
