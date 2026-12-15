package monitor

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/shim"
)

func TestPoints(t *testing.T) {
	start := time.Unix(1000, 0)
	at := func(sec int, cpu int64, read uint64) sample {
		return sample{at: start.Add(time.Duration(sec) * time.Second), run: start,
			st: shim.Stats{Used: 7, Limit: 9, Usage: kernel.Usage{UserNs: cpu, SysNs: cpu, ReadBytes: read}}}
	}
	if _, ok := at(0, 1, 1).since(sample{}); ok {
		t.Error("a point without an earlier sample")
	}
	p, ok := at(3, 2e9, 300).since(at(1, 1e9, 100))
	if !ok || p.CPU != 1 || p.Read != 100 || p.Mem != 7 || p.T != 1003_000 {
		t.Errorf("point %+v, %v", p, ok)
	}
	if p, ok := at(3, 1e9, 50).since(at(1, 1e9, 100)); ok {
		t.Errorf("point over a reset: %+v", p)
	}
	next := at(3, 2e9, 300)
	next.run = start.Add(time.Second)
	if p, ok := next.since(at(1, 1e9, 100)); ok {
		t.Errorf("point over a restart: %+v", p)
	}

	var s series
	for i := range 4000 {
		s.add(at(i, int64(i)*1e6, 0), nil)
	}
	if ps := s.after(0); len(ps) != 3601 || ps[0].T != 1_399_000 {
		t.Errorf("%d points from %d", len(ps), ps[0].T)
	}
	if ps := s.after(4_998_000); len(ps) != 1 || ps[0].T != 4_999_000 {
		t.Errorf("last points: %+v", ps)
	}
}

func TestSplitText(t *testing.T) {
	const text = "aé日本🐢\xff\xfez\n"
	for size := 1; size < 8; size++ {
		var s splitText
		got := ""
		for b := []byte(text); len(b) > 0; {
			n := min(size, len(b))
			got += s.add(b[:n])
			b = b[n:]
		}
		if got != text {
			t.Errorf("pieces of %d bytes: %q", size, got)
		}
	}
	var s splitText
	if got := s.add([]byte("a\xe6\x97")); got != "a" {
		t.Errorf("half a character was passed on: %q", got)
	}
}

func TestAccess(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := New(d)
	if len(s.Token) != 64 {
		t.Errorf("token of %d digits", len(s.Token))
	}
	good := "Bearer " + s.Token
	for _, c := range []struct {
		method, host, path, auth string
		code                     int
		site                     string // of the page that sends it: own, other or none (not a browser)
	}{
		{"GET", "127.0.0.1:2370", "/", "", 200, ""},
		{"GET", "localhost:2370", "/api/containers", good, 200, ""},
		{"GET", "[::1]:2370", "/api/containers", good, 200, ""},
		{"GET", "localhost", "/api/metrics", good, 200, ""},
		{"GET", "localhost", "/api/", good, 200, ""},
		{"GET", "localhost", "/api/containers/none", good, 404, ""},
		{"GET", "localhost", "/api/nothing", good, 404, ""},
		// Without a token from this machine.
		{"GET", "localhost", "/api/containers", "", 200, ""},
		{"GET", "localhost", "/api/containers", "", 200, "own"},
		{"DELETE", "localhost", "/api/containers/none", "", 404, "own"},
		// From other pages, without the right token.
		{"GET", "localhost", "/api/", "", 401, "other"},
		{"GET", "localhost", "/api/containers", "", 401, "other"},
		{"GET", "localhost", "/api/containers", "Bearer ", 401, "other"},
		{"GET", "localhost", "/api/containers", "Bearer " + s.Token[1:], 401, "other"},
		{"GET", "localhost", "/api/containers", s.Token, 401, "other"},
		{"GET", "localhost", "/api/stream", "", 401, "other"},
		{"GET", "localhost", "/api/nothing", "", 401, "other"},
		{"GET", "localhost", "/api/containers?token=" + s.Token, "", 401, "other"},
		// Names that others control.
		{"GET", "evil.example", "/", "", 403, ""},
		{"GET", "evil.example:2370", "/api/containers", good, 403, ""},
		{"GET", "192.168.1.2:2370", "/api/containers", good, 403, ""},
		{"GET", "localhost.evil.example", "/api/containers", good, 403, ""},
		{"GET", "", "/api/containers", good, 403, ""},
		// Only some things can be changed, and not without the token.
		{"POST", "localhost", "/api/containers", good, 405, ""},
		{"PUT", "localhost", "/api/containers/none", good, 405, ""},
		{"POST", "localhost", "/api/containers/none/exec", good, 404, ""},
		{"DELETE", "localhost", "/api/containers/none", good, 404, ""},
		{"DELETE", "localhost", "/api/containers/none", "", 401, "other"},
		{"POST", "localhost", "/api/containers/none/start", "", 401, "other"},
		{"POST", "localhost", "/api/images/pull?ref=x", "", 401, "other"},
		{"POST", "localhost", "/api/images/prune", "", 401, "other"},
		{"DELETE", "localhost", "/api/images?ref=x", "", 401, "other"},
		{"DELETE", "localhost", "/api/volumes/x", "", 401, "other"},
		{"DELETE", "localhost", "/api/networks/x", "", 401, "other"},
		{"POST", "localhost", "/api/settings/x?on=1", "", 401, "other"},
		{"GET", "localhost", "/api/settings", "", 401, "other"},
	} {
		r := httptest.NewRequest(c.method, "http://localhost"+c.path, nil)
		r.Host = c.host
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		switch c.site {
		case "own":
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Origin", "http://"+c.host)
		case "other":
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Origin", "http://evil.example")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s %s%s with %.12q: %d %s, want %d", c.method, c.host, c.path, c.auth, w.Code, w.Body, c.code)
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
			t.Errorf("%s: policy %q", c.path, csp)
		}
	}
}

func TestViewer(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := New(d)
	if len(s.ViewToken) != 64 || s.ViewToken == s.Token {
		t.Fatalf("view token %q", s.ViewToken)
	}
	view, full := "Bearer "+s.ViewToken, "Bearer "+s.Token
	v := s.Viewer()
	for _, c := range []struct {
		method, host, path, auth string
		code                     int
		body                     string
	}{
		{"GET", "100.64.1.2:2371", "/", "", 200, ""},
		{"GET", "100.64.1.2:2371", "/api/", view, 200, `"ViewOnly":true`},
		{"GET", "192.168.1.2", "/api/containers", view, 200, ""},
		{"GET", "[fd7a::1]:2371", "/api/metrics", view, 200, ""},
		{"GET", "100.64.1.2:2371", "/api/files", view, 503, ""}, // no directory in this test
		{"GET", "localhost:2371", "/api/containers", view, 200, ""},
		// Files that services send, as on the page on this machine.
		{"GET", "100.64.1.2:2371", "/api/files/x", view, 404, ""},
		{"GET", "100.64.1.2:2371", "/api/files/x/bdf", view, 404, ""},
		{"DELETE", "100.64.1.2:2371", "/api/files", view, 200, ""},
		{"GET", "100.64.1.2:2371", "/api/files/x", "", 401, ""},
		// Not with the token of the page on this machine.
		{"GET", "100.64.1.2:2371", "/api/containers", full, 401, ""},
		{"GET", "100.64.1.2:2371", "/api/containers", "", 401, ""},
		// Values of environment variables.
		{"GET", "100.64.1.2:2371", "/api/containers/x/env?name=A", view, 403, ""},
		// Names that others control.
		{"GET", "evil.example:2371", "/api/containers", view, 403, ""},
		{"GET", "", "/api/containers", view, 403, ""},
	} {
		r := httptest.NewRequest(c.method, "http://localhost"+c.path, nil)
		r.Host = c.host
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		w := httptest.NewRecorder()
		v.ServeHTTP(w, r)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s %s%s with %.12q: %d %s, want %d", c.method, c.host, c.path, c.auth, w.Code, w.Body, c.code)
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
			t.Errorf("%s: policy %q", c.path, csp)
		}
	}
	// The page on this machine is not changed.
	r := httptest.NewRequest("GET", "http://localhost/api/", nil)
	r.Header.Set("Authorization", full)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ViewOnly":false`) {
		t.Errorf("local: %d %s", w.Code, w.Body)
	}
	// It needs no token, but the view token does not let other pages in.
	r.Header.Set("Authorization", view)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Errorf("local with the view token from another page: %d", w.Code)
	}
}
