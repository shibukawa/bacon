package monitor

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/kernel"
)

//go:generate go run ./genbdf

//go:embed web
var webFiles embed.FS

// Server serves the page and its data. Only the data needs the token: it is in
// the Authorization header, as a cookie would also go to pages that containers
// serve on other ports of this machine.
type Server struct {
	Token string
	// ViewToken is for the page served by Viewer, which may be reached from
	// other machines.
	ViewToken string
	// About and Features are for the settings page. They are set before the
	// server is used.
	About    About
	Features []Feature
	Options  []Option

	hub      *hub
	traces   *traces
	sights   sights
	flows    flows
	untraced untraced
	files    filestore
	mux      *http.ServeMux

	relayed chan relayed

	converting chan struct{}
	convertEnv []string // more for the process; for tests
}

// New returns a server for the containers of d, which must not run yet. Run has
// to run meanwhile.
func New(d *api.Daemon) *Server {
	b := make([]byte, 32)
	rand.Read(b)
	v := make([]byte, 32)
	rand.Read(v)
	s := &Server{Token: hex.EncodeToString(b), ViewToken: hex.EncodeToString(v), hub: &hub{d: d, series: map[string]*series{}}, traces: newTraces(), mux: http.NewServeMux(), relayed: make(chan relayed, 16), converting: make(chan struct{}, 1)}
	d.OnSpans, d.OnCheck = s.receive, s.checked
	d.OnBursts = func(c *api.Ctr, l []kernel.Burst) {
		s.flows.receive(c, l)
		s.untraced.check() // answers of requests without a trace
	}
	d.OnSightings = func(c *api.Ctr, l []kernel.Sighting) {
		traced := slices.DeleteFunc(slices.Clone(l), func(x kernel.Sighting) bool { return x.Trace == "" })
		s.sights.receive(c, traced)
		s.flows.saw(c, traced)
		s.untraced.saw(originOf(c), l)
	}
	s.untraced.flows, s.untraced.add, s.untraced.now = &s.flows, s.traces.add, time.Now
	s.traces.flows = &s.flows
	d.OnFile = func(c *api.Ctr, f httptap.File) { s.files.add(originOf(c), f) }
	s.hub.keep = s.files.keep
	web, _ := fs.Sub(webFiles, "web")
	s.mux.Handle("GET /", http.FileServerFS(web))
	handle := func(pattern string, f func(http.ResponseWriter, *http.Request) error) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.authorized(r, viewing(r)) {
				fail(w, 401, "the token is missing or of an earlier run of bacon serve; get the address with: bacon ui --remote")
				return
			}
			if err := f(w, r); err != nil {
				code := 500
				if c, ok := err.(interface{ StatusCode() int }); ok {
					code = c.StatusCode()
				}
				fail(w, code, err.Error())
			}
		})
	}
	// private is for what only the page on this machine may have: values of
	// environment variables. Files that services send are on both pages, as
	// the token of the other one protects them as well.
	private := func(f func(http.ResponseWriter, *http.Request) error) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, r *http.Request) error {
			if viewing(r) {
				fail(w, 403, "this page is only for looking; open the monitor on the machine of bacon serve for this")
				return nil
			}
			return f(w, r)
		}
	}
	data := func(pattern string, f func(http.ResponseWriter, *http.Request) error) { handle("GET /api/"+pattern, f) }
	// change is for what changes containers, images, volumes, networks or the
	// settings of this machine: only the page on this machine may ask for it.
	change := func(pattern string, f func(http.ResponseWriter, *http.Request) error) {
		handle(pattern, private(func(w http.ResponseWriter, r *http.Request) error {
			if !ownPage(r) {
				fail(w, 403, "only the monitor's own page may change something")
				return nil
			}
			return f(w, r)
		}))
	}
	ctr := func(f func(http.ResponseWriter, *http.Request, *api.Ctr) error) func(http.ResponseWriter, *http.Request) error {
		return func(w http.ResponseWriter, r *http.Request) error {
			c, err := d.Lookup(r.PathValue("id"))
			if err != nil {
				return err
			}
			return f(w, r, c)
		}
	}
	data("{$}", func(w http.ResponseWriter, r *http.Request) error {
		return reply(w, map[string]any{"ViewOnly": viewing(r)})
	})
	data("containers", s.containers)
	data("containers/{id}", ctr(s.container))
	data("containers/{id}/processes", ctr(s.processes))
	data("containers/{id}/logs", ctr(s.logs))
	data("containers/{id}/health", ctr(s.health))
	data("containers/{id}/env", private(ctr(s.env)))
	data("metrics", s.metrics)
	data("stream", s.stream)
	data("map", s.drawMap)
	data("traces", s.listTraces)
	data("traces/{id}", s.trace)
	data("traces/{id}/moves", s.moves)
	data("files", s.listFiles)
	data("files/{id}", s.file)
	data("files/{id}/{as}", s.file)
	data("requests/{id}", s.request)
	handle("DELETE /api/files", s.clearFiles)
	change("POST /api/containers/{id}/{action}", ctr(s.act))
	change("DELETE /api/containers/{id}", ctr(s.removeContainer))
	data("images", s.images)
	change("POST /api/images/pull", s.pull)
	change("POST /api/images/prune", s.pruneImages)
	change("DELETE /api/images", s.removeImage)
	data("volumes", s.volumes)
	change("DELETE /api/volumes/{name}", s.removeVolume)
	data("networks", s.networks)
	change("DELETE /api/networks/{id}", s.removeNetwork)
	data("settings", private(s.settings))
	change("POST /api/settings/{name}", s.setFeature)
	change("POST /api/options/{name}", s.setOption)
	change("POST /api/projects/{name}/{action}", s.actProject)
	change("DELETE /api/projects/{name}", s.removeProject)
	data("", func(w http.ResponseWriter, r *http.Request) error {
		fail(w, 404, "no such resource")
		return nil
	})
	return s
}

// Run measures the containers until ctx is done.
func (s *Server) Run(ctx context.Context) {
	go s.sortRelayed(ctx)
	go s.expireFiles(ctx)
	go s.untraced.run(ctx)
	s.hub.run(ctx)
}

// KeepFiles lets pages ask to keep files, in a new directory in temp. Close
// deletes it.
func (s *Server) KeepFiles(temp string) error { return s.files.open(temp) }

// Close deletes the files that were kept.
func (s *Server) Close() { s.files.close() }

// authorized reports whether r may have the data. The page for other machines
// needs ViewToken. On this machine no token is needed, as for the Engine API:
// ServeHTTP takes only names of this machine, guestguard refuses containers,
// and other pages in a browser cannot read the answers. What those could send
// anyway is refused by ownPage. Token is still taken.
func (s *Server) authorized(r *http.Request, view bool) bool {
	if view {
		return hasToken(r, s.ViewToken)
	}
	return ownPage(r) || hasToken(r, s.Token)
}

func hasToken(r *http.Request, want string) bool {
	t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(t), []byte(want)) == 1
}

type viewKey struct{}

// viewing reports whether r came through Viewer.
func viewing(r *http.Request) bool { return r.Context().Value(viewKey{}) != nil }

// Viewer returns a handler of the page for other machines. It takes
// ViewToken, and leaves out the values of environment variables, and it
// changes no container, image, volume, network or setting. Logs, command
// lines, traces and the files that services send are there as they are. As the page is reached by an address of this
// machine, other names are refused, against DNS rebinding.
func (s *Server) Viewer() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.secure(w)
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err != nil && !strings.EqualFold(host, "localhost") {
			fail(w, 403, "open the monitor with the IP address of this machine")
			return
		}
		s.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), viewKey{}, true)))
	})
}

// local reports whether the Host header names this machine itself. Other names
// may have been made to resolve to it (DNS rebinding).
func local(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && a.IsLoopback()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.secure(w)
	if !local(r.Host) {
		fail(w, 403, "the monitor is only available as localhost or 127.0.0.1")
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) secure(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func reply(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
	return nil
}

type overview struct {
	Now        int64 // Unix ms
	CPUs       int
	Containers []Row
	Traces     int64 // changes when spans arrive
	Files      int64 // changes when files are found or deleted
}

func (s *Server) overview() overview {
	return overview{time.Now().UnixMilli(), runtime.NumCPU(), s.hub.rows(), s.traces.state(), s.files.state()}
}

func (s *Server) containers(w http.ResponseWriter, r *http.Request) error {
	return reply(w, s.overview())
}

func (s *Server) container(w http.ResponseWriter, r *http.Request, c *api.Ctr) error {
	return reply(w, c.Details())
}

// env returns the value of one variable: the page shows only the ones the user
// asks for.
func (s *Server) env(w http.ResponseWriter, r *http.Request, c *api.Ctr) error {
	v, ok := c.Env(r.URL.Query().Get("name"))
	if !ok {
		fail(w, 404, "no such variable")
		return nil
	}
	return reply(w, map[string]string{"value": v})
}

// Proc is a process in the list.
type Proc struct {
	PID, PPID             int
	UID                   uint32
	Name, Cmd, State      string
	Started               int64   // Unix ms
	CPU                   float64 // seconds
	Threads, Files        int
	RSS                   uint64
	ReadBytes, WriteBytes uint64
}

func (s *Server) processes(w http.ResponseWriter, r *http.Request, c *api.Ctr) error {
	ps, err := c.Processes()
	if err != nil {
		return err
	}
	out := []Proc{}
	for _, p := range ps {
		out = append(out, Proc{
			PID: p.PID, PPID: p.PPID, UID: p.UID, Name: p.Name, Cmd: p.Cmd, State: p.State, Started: p.Start.UnixMilli(),
			CPU: p.CPU.Seconds(), Threads: p.Threads, Files: p.Files, RSS: p.RSS, ReadBytes: p.ReadBytes, WriteBytes: p.WriteBytes,
		})
	}
	return reply(w, map[string]any{"Now": time.Now().UnixMilli(), "Processes": out})
}

// metrics returns the points after ?since= by container ID.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) error {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	out := map[string][]Point{}
	for _, c := range s.hub.d.Containers() {
		if want := r.URL.Query().Get("container"); want == "" || want == c.ID {
			out[c.ID] = s.hub.get(c.ID).after(since)
		}
	}
	return reply(w, out)
}

// lines writes JSON values, one per line.
type lines struct {
	w   *bufio.Writer
	enc *json.Encoder
	rc  *http.ResponseController
}

const writeTimeout = 30 * time.Second

func startLines(w http.ResponseWriter) *lines {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(200)
	l := &lines{w: bufio.NewWriterSize(w, 32<<10), rc: http.NewResponseController(w)}
	l.enc = json.NewEncoder(l.w)
	return l
}

func (l *lines) write(v any) error {
	l.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	return l.enc.Encode(v)
}

func (l *lines) flush() error {
	l.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := l.w.Flush(); err != nil {
		return err
	}
	return l.rc.Flush()
}

// stream sends the overview every second, and sightings at once; those of
// health checks only with ?health=1. With ?http=1 the HTTP requests of the
// containers are kept meanwhile, and with ?files=1 also the files in them.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	if files := q.Get("files") == "1"; files || q.Get("http") == "1" {
		s.files.wanted.Add(1)
		defer s.files.wanted.Add(-1)
		if files {
			s.files.contents.Add(1)
			defer s.files.contents.Add(-1)
		}
	}
	s.hub.viewers.Add(1)
	defer s.hub.viewers.Add(-1)
	l := startLines(w)
	tick := time.NewTicker(fastInterval)
	defer tick.Stop()
	seen, pos, stop := s.sights.follow()
	defer stop()
	maps := mapmaker{make: s.atlas}
	all, checks := showHealth(r), healthSights{}
	for {
		if l.write(s.overview()) != nil || l.flush() != nil {
			return nil
		}
		for wait := true; wait; {
			select {
			case <-tick.C:
				wait = false
			case <-seen:
				var news []sighted
				news, pos = s.sights.after(pos)
				if !all {
					news = checks.pass(maps.get(), news)
				}
				if len(news) == 0 {
					continue
				}
				if l.write(map[string]any{"Seen": maps.get().place(news)}) != nil || l.flush() != nil {
					return nil
				}
			case <-r.Context().Done():
				return nil
			}
		}
	}
}

type logLine struct {
	T       int64  `json:"t,omitempty"` // Unix ms
	Stream  int    `json:"s,omitempty"` // 1 stdout, 2 stderr
	Text    string `json:"d,omitempty"` // not necessarily a line
	Skipped bool   `json:"skipped,omitempty"`
}

// logs sends the last ?tail= lines of the output and, with ?follow=1, what
// comes after them.
func (s *Server) logs(w http.ResponseWriter, r *http.Request, c *api.Ctr) error {
	tail, err := strconv.Atoi(r.URL.Query().Get("tail"))
	if err != nil {
		tail = -1
	}
	l := startLines(w)
	var text [3]splitText
	err = c.WatchLogs(r.Context(), tail, r.URL.Query().Get("follow") == "1", func(e api.LogEntry) error {
		if e.Skipped {
			text = [3]splitText{}
			if err := l.write(logLine{Skipped: true}); err != nil {
				return err
			}
		}
		if e.Stream < 1 || e.Stream > 2 {
			return nil
		}
		if d := text[e.Stream].add(e.Data); d != "" {
			return l.write(logLine{T: e.At.UnixMilli(), Stream: e.Stream, Text: d})
		}
		return nil
	}, l.flush)
	if err != nil && !errors.Is(err, context.Canceled) {
		return nil // the client is gone or too slow; it connects again
	}
	l.flush()
	return nil
}

// splitText puts characters together that were split between two writes.
type splitText struct{ rest []byte }

func (s *splitText) add(b []byte) string {
	b = append(s.rest, b...)
	n := len(b)
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if c := b[len(b)-i]; utf8.RuneStart(c) {
			if !utf8.FullRune(b[len(b)-i:]) {
				n -= i
			}
			break
		}
	}
	s.rest = append([]byte(nil), b[n:]...)
	return string(b[:n])
}
