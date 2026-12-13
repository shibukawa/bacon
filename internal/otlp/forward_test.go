package otlp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestForwardURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://127.0.0.1:4318":           "http://127.0.0.1:4318/v1/traces",
		"http://127.0.0.1:4318/":          "http://127.0.0.1:4318/v1/traces",
		"https://otel.example/a/":         "https://otel.example/a/v1/traces",
		"http://127.0.0.1:4318/v1/traces": "http://127.0.0.1:4318/v1/traces",
		"127.0.0.1:4318":                  "",
		"localhost:4318":                  "",
		"grpc://localhost:4317":           "",
		"http://localhost:4318?x=1":       "",
		"http://":                         "",
	} {
		if got, err := ForwardURL(in); got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
}

func TestForwarder(t *testing.T) {
	var fail atomic.Int32
	got := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() > 0 {
			w.WriteHeader(int(fail.Swap(0)))
			return
		}
		b, _ := io.ReadAll(r.Body)
		got <- r.URL.Path + " " + r.Header.Get("Content-Type") + " " + r.Header.Get("Content-Encoding") + " " + string(b)
	}))
	defer srv.Close()
	url, err := ForwardURL(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	reports := make(chan error, 10)
	f := NewForwarder(url, func(err error) { reports <- err })
	want := func(s string) {
		t.Helper()
		select {
		case g := <-got:
			if g != s {
				t.Errorf("%q, want %q", g, s)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%q did not arrive", s)
		}
	}
	f.Add(Request{"application/json", "gzip", []byte("1")})
	want("/v1/traces application/json gzip 1")
	fail.Store(503) // for a moment
	f.Add(Request{Type: "x", Body: []byte("2")})
	want("/v1/traces x  2")
	fail.Store(400) // will not get better
	f.Add(Request{Type: "x", Body: []byte("3")})
	if err := <-reports; !strings.Contains(err.Error(), "400") {
		t.Error(err)
	}
	f.Add(Request{Type: "x", Body: make([]byte, maxForward+1)}) // left out
	f.Add(Request{Type: "x", Body: []byte("4")})
	want("/v1/traces x  4")
	if len(reports) > 0 {
		t.Error(<-reports)
	}
}

func TestReceiverForwards(t *testing.T) {
	r, _, _ := start(t)
	var out []Request
	r.Forward = func(q Request) { out = append(out, q) }

	q := httptest.NewRequest("POST", "/v1/traces", strings.NewReader("{}"))
	q.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(httptest.NewRecorder(), q)
	bad := httptest.NewRequest("POST", "/v1/traces", strings.NewReader("{"))
	bad.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(httptest.NewRecorder(), bad)
	if len(out) != 1 || out[0].Type != "application/json" || string(out[0].Body) != "{}" {
		t.Errorf("%+v", out)
	}
}
