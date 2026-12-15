package api

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/container"
)

// Testcontainers starts Ryuk (testcontainers/ryuk), a container that removes
// what the tests left once they end. It does that through the Engine API,
// with the host's Docker socket bind-mounted at /var/run/docker.sock. bacon
// refuses the Engine API to containers (see package guestguard), because it
// can mount any file of the user.
//
// Instead, a Ryuk container gets an API of its own: DOCKER_HOST points it to
// a listener on the host's loopback address with a secret path that only this
// container knows. That API lists and removes containers, networks, volumes
// and images, and only those with labels of Testcontainers, which it puts on
// everything it creates. Nothing can be created, started or mounted through
// it.

// byTestcontainers reports whether labels say that Testcontainers created a
// container, network, volume or image: org.testcontainers=true, and the ID of
// the session, which some versions call org.testcontainers.sessionId and
// others org.testcontainers.session-id.
func byTestcontainers(labels map[string]string) bool {
	for k := range labels {
		if k == "org.testcontainers" || strings.HasPrefix(k, "org.testcontainers.") {
			return true
		}
	}
	return false
}

// dockerSocket is where containers expect the Docker socket.
const dockerSocket = "/var/run/docker.sock"

// isRyuk reports whether ref names the image of Ryuk, also from another
// registry (Testcontainers can substitute the hub).
func isRyuk(ref string) bool {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref == "testcontainers/ryuk" || strings.HasSuffix(ref, "/testcontainers/ryuk")
}

// withoutDockerSocket removes the mounts of the Docker socket from host and
// reports whether there was one.
func withoutDockerSocket(host *HostConfig) bool {
	n := len(host.Binds) + len(host.Mounts)
	host.Binds = slices.DeleteFunc(slices.Clone(host.Binds), func(b string) bool {
		parts := strings.Split(b, ":")
		return len(parts) >= 2 && parts[len(parts)-1] == dockerSocket ||
			len(parts) >= 3 && parts[len(parts)-2] == dockerSocket
	})
	host.Mounts = slices.DeleteFunc(slices.Clone(host.Mounts), func(m Mount) bool {
		return m.Type == "bind" && m.Target == dockerSocket
	})
	return len(host.Binds)+len(host.Mounts) < n
}

// reaperAPI is the API for Ryuk containers.
type reaperAPI struct {
	d      *Daemon
	mu     sync.Mutex
	ln     net.Listener
	tokens map[string]string // secret path -> container ID
}

// asRyuk prepares the configuration of a Ryuk container that wants the
// Docker socket: it gets DOCKER_HOST with a new secret instead. It returns
// the secret, to be bound to the container with bind, or "".
func (d *Daemon) asRyuk(cfg *ContainerConfig, host *HostConfig) (string, error) {
	if !isRyuk(cfg.Image) || !withoutDockerSocket(host) {
		return "", nil
	}
	r := &d.reaper
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ln == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", fmt.Errorf("API for Ryuk: %w", err)
		}
		r.d, r.ln, r.tokens = d, ln, map[string]string{}
		hs := &http.Server{Handler: r, ReadHeaderTimeout: 30 * time.Second}
		go hs.Serve(ln)
	}
	token := container.NewID()
	r.tokens[token] = ""
	_, port, _ := net.SplitHostPort(r.ln.Addr().String())
	cfg.Env = slices.DeleteFunc(slices.Clone(cfg.Env), func(e string) bool { return strings.HasPrefix(e, "DOCKER_HOST=") })
	cfg.Env = append(cfg.Env, "DOCKER_HOST=tcp://host.docker.internal:"+port+"/"+token)
	return token, nil
}

// bind ties a secret to the container that has it, or forgets it with "".
func (r *reaperAPI) bind(token, id string) {
	if token == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == "" {
		delete(r.tokens, token)
	} else {
		r.tokens[token] = id
	}
}

// forget drops the secret of a removed container.
func (r *reaperAPI) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.tokens, func(_, v string) bool { return v == id })
}

// allowed reports whether a request to the Ryuk API may go on, with path
// without the secret and the API version.
func (r *reaperAPI) allowed(method, path string) bool {
	switch method {
	case "HEAD", "GET":
		switch path {
		case "/_ping", "/version", "/containers/json", "/networks", "/volumes", "/images/json":
			return true
		}
	case "DELETE":
		for _, p := range []string{"/containers/", "/networks/", "/volumes/"} {
			if rest, ok := strings.CutPrefix(path, p); ok && rest != "" && !strings.Contains(rest, "/") {
				return true
			}
		}
		rest, ok := strings.CutPrefix(path, "/images/") // names of images have slashes
		return ok && rest != ""
	}
	return false
}

func (r *reaperAPI) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	token, path, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/"), "/")
	r.mu.Lock()
	known := false
	for t, id := range r.tokens {
		known = known || id != "" && subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1
	}
	r.mu.Unlock()
	if !known {
		http.NotFound(w, req)
		return
	}
	path = versionPrefix.ReplaceAllString("/"+path, "")
	if !r.allowed(req.Method, path) {
		fmt.Fprintf(os.Stderr, "bacon: refused %s %s to Ryuk\n", req.Method, path)
		writeErr(w, &apiError{403, "bacon gives Ryuk only what it needs to remove what Testcontainers created"})
		return
	}
	if req.Method == "DELETE" {
		kind, name, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		if labels, ok := r.d.labelsOf(kind, name); ok && !byTestcontainers(labels) {
			writeErr(w, &apiError{403, "bacon lets Ryuk remove only what Testcontainers created"})
			return
		}
	}
	s := &Server{D: r.d, mux: http.NewServeMux()}
	s.routes()
	req.URL.Path = path
	w.Header().Set("Api-Version", APIVersion)
	w.Header().Set("Ostype", "linux")
	if req.Method != "GET" || path == "/_ping" || path == "/version" {
		s.mux.ServeHTTP(w, req)
		return
	}
	// Lists keep what Testcontainers created.
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	maps.Copy(w.Header(), rec.Header())
	body := rec.Body.Bytes()
	if rec.Code == 200 {
		body = onlySessions(body)
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(rec.Code)
	w.Write(body)
}

// onlySessions keeps the entries of a list (or of its Volumes) that
// Testcontainers created.
func onlySessions(body []byte) []byte {
	keep := func(l []any) []any {
		return slices.DeleteFunc(l, func(e any) bool {
			m, _ := e.(map[string]any)
			labels, _ := m["Labels"].(map[string]any)
			s := map[string]string{}
			for k := range labels {
				s[k] = ""
			}
			return !byTestcontainers(s)
		})
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return []byte("[]")
	}
	switch x := v.(type) {
	case []any:
		v = keep(x)
	case map[string]any:
		l, _ := x["Volumes"].([]any)
		x["Volumes"] = keep(l)
	default:
		return []byte("[]")
	}
	var b bytes.Buffer
	json.NewEncoder(&b).Encode(v)
	return b.Bytes()
}

// labelsOf returns the labels of a container, network, volume or image, and
// false if there is none of that name.
func (d *Daemon) labelsOf(kind, name string) (map[string]string, bool) {
	switch kind {
	case "containers":
		c, err := d.Lookup(name)
		if err != nil {
			return nil, false
		}
		return merged(c.Image.Config.Config.Labels, c.Config.Labels), true
	case "networks":
		d.mu.Lock()
		defer d.mu.Unlock()
		n, err := d.networkLocked(name)
		if err != nil {
			return nil, false
		}
		return n.Labels, true
	case "volumes":
		v, err := d.volume(name)
		if err != nil {
			return nil, false
		}
		return v.Labels, true
	case "images":
		im, err := d.Store.Lookup(name)
		if err != nil {
			return nil, false
		}
		return im.Config.Config.Labels, true
	}
	return nil, false
}
