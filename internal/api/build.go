package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/build"
	"github.com/shibukawa/bacon/internal/image"
)

// newBuilder sets up image builds for the daemon.
func (d *Daemon) newBuilder() error {
	e, err := build.NewEngine(d.Store)
	if err != nil {
		return err
	}
	e.InUse = func() (ims []*image.Image) {
		for _, c := range d.list() {
			ims = append(ims, c.Image)
		}
		return ims
	}
	e.OnImage = func(im *image.Image, names []string) {
		if len(names) == 0 {
			d.event("image", "build", im.ID, map[string]string{})
		}
		for _, n := range names {
			d.event("image", "tag", im.ID, map[string]string{"name": image.ShortName(n)})
		}
	}
	d.Builder = e
	return nil
}

func (s *Server) buildRoutes() {
	s.mux.HandleFunc("POST /session", func(w http.ResponseWriter, r *http.Request) {
		if err := s.D.Builder.ServeSession(w, r); err != nil && s.D.Trace != nil {
			fmt.Fprintln(s.D.Trace, "session:", err) // the connection is gone
		}
	})
	s.mux.HandleFunc("POST /grpc", s.grpc)
	s.mux.HandleFunc("POST /build", s.classicBuild)
	s.mux.HandleFunc("POST /build/prune", s.buildPrune)
}

// bufferedConn is a connection whose first bytes were already read.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// grpc serves the BuildKit API to docker buildx.
func (s *Server) grpc(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "h2c" {
		writeErr(w, badRequest("the gRPC endpoint needs an upgrade to h2c"))
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeErr(w, errors.New("hijack unsupported"))
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		writeErr(w, err)
		return
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"); err != nil {
		return
	}
	s.D.Builder.ServeGRPC(bufferedConn{conn, rw.Reader})
}

// classicBuild is the API used with DOCKER_BUILDKIT=0 and by older clients:
// the context is the request body, the output a stream of JSON messages.
func (s *Server) classicBuild(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o := build.Options{
		ContextTar: r.Body, Dockerfile: q.Get("dockerfile"), Tags: q["t"], Target: q.Get("target"),
		NoCache: qbool(r, "nocache"), Pull: qbool(r, "pull"), ExtraHosts: q["extrahosts"],
		Network: q.Get("networkmode"), Platform: q.Get("platform"), BuildArgs: map[string]string{},
	}
	creds, err := registryConfig(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	o.Creds = creds
	if remote := q.Get("remote"); remote != "" {
		if remote == "client-session" {
			writeErr(w, badRequest("builds with a client session need docker buildx"))
			return
		}
		o.Remote, o.ContextTar = remote, nil
	}
	if v := q.Get("buildargs"); v != "" {
		var args map[string]*string
		if err := json.Unmarshal([]byte(v), &args); err != nil {
			writeErr(w, badRequest("invalid buildargs: "+err.Error()))
			return
		}
		for k, v := range args {
			if v != nil {
				o.BuildArgs[k] = *v
			}
		}
	}
	if v := q.Get("cachefrom"); v != "" {
		if err := json.Unmarshal([]byte(v), &o.CacheFrom); err != nil {
			writeErr(w, badRequest("invalid cachefrom: "+err.Error()))
			return
		}
	}
	if v := q.Get("labels"); v != "" {
		if err := json.Unmarshal([]byte(v), &o.Labels); err != nil {
			writeErr(w, badRequest("invalid labels: "+err.Error()))
			return
		}
	}

	// HTTP/1 servers stop reading the request once the response starts.
	http.NewResponseController(w).EnableFullDuplex()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	out := &buildStream{w: w}
	if !qbool(r, "q") {
		o.Progress = out
	}
	im, err := s.D.Builder.Build(r.Context(), o)
	if err != nil {
		out.send(streamError(err))
		return
	}
	out.send(map[string]any{"aux": map[string]string{"ID": im.ID}})
	if qbool(r, "q") {
		out.send(map[string]any{"stream": im.ID + "\n"})
		return
	}
	fmt.Fprintf(out, "Successfully built %s\n", image.ShortID(im.ID))
	for _, t := range o.Tags {
		fmt.Fprintf(out, "Successfully tagged %s\n", image.ShortName(image.NormalizeName(t)))
	}
}

// buildStream writes text as "stream" messages.
type buildStream struct{ w http.ResponseWriter }

func (b *buildStream) send(v any) {
	json.NewEncoder(b.w).Encode(v)
	if f, ok := b.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (b *buildStream) Write(p []byte) (int, error) {
	b.send(map[string]string{"stream": string(p)})
	return len(p), nil
}

func (s *Server) buildPrune(w http.ResponseWriter, r *http.Request) {
	match, err := buildPruneFilter(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	removed, freed, err := s.D.Builder.PruneMatching(qbool(r, "all"), match)
	if err != nil {
		writeErr(w, conflict(err.Error()))
		return
	}
	ids := []string{}
	for _, u := range removed {
		ids = append(ids, u.ID)
	}
	writeJSON(w, 200, map[string]any{"CachesDeleted": ids, "SpaceReclaimed": freed})
}

// buildCacheTypes are the types of docker builder prune --filter type= by
// the kinds of entries of the build cache.
var buildCacheTypes = map[string]string{"step": "regular", "mount": "exec.cachemount", "context": "source.local", "image": "regular"}

// buildPruneFilter reads the filters of POST /build/prune. Entries of bacon's
// build cache are never in use or shared.
func buildPruneFilter(r *http.Request) (func(build.Usage) bool, error) {
	filters, err := parseFilters(r.URL.Query().Get("filters"))
	if err != nil {
		return nil, badRequest("invalid filters: " + err.Error())
	}
	var until time.Time
	for k, vals := range filters {
		switch k {
		case "until":
			if len(vals) != 1 {
				return nil, badRequest("invalid filter 'until': give one value")
			}
			if until, err = parseUntil(vals[0], time.Now()); err != nil {
				return nil, badRequest("invalid filter 'until=" + vals[0] + "': " + err.Error())
			}
		case "id", "type", "description", "parent", "inuse", "shared", "private":
		default:
			return nil, badRequest("invalid filter '" + k + "'")
		}
	}
	one := func(k string, ok func(v string) bool) bool {
		vals := filters[k]
		for _, v := range vals {
			if ok(v) {
				return true
			}
		}
		return len(vals) == 0
	}
	return func(u build.Usage) bool {
		return (until.IsZero() || u.Created.Before(until)) &&
			one("id", func(v string) bool { return strings.HasPrefix(u.ID, v) }) &&
			one("type", func(v string) bool { return buildCacheTypes[u.Kind] == v }) &&
			one("description", func(v string) bool { return strings.Contains(u.Desc, v) }) &&
			one("parent", func(string) bool { return false }) &&
			one("inuse", func(v string) bool { return !isTrue(v) }) &&
			one("shared", func(v string) bool { return !isTrue(v) }) &&
			one("private", func(v string) bool { return isTrue(v) })
	}, nil
}
