package image

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// tokenRegistry asks for a bearer token, as Docker Hub does, from its own
// token service, which takes alice:secret.
func tokenRegistry(t *testing.T) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.URL.Query().Has("scope") {
				t.Errorf("login asked for a scope: %s", r.URL.RawQuery)
			}
			if u, p, ok := r.BasicAuth(); !ok || u != "alice" || p != "secret" {
				w.WriteHeader(401)
				return
			}
			w.Write([]byte(`{"token":"tok"}`))
		case "/v2/":
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="test"`)
				w.WriteHeader(401)
			}
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLogin(t *testing.T) {
	ctx := context.Background()
	tok := tokenRegistry(t)
	host := strings.TrimPrefix(tok.URL, "http://")
	if err := Login(ctx, host, "alice", "secret"); err != nil {
		t.Errorf("token: %v", err)
	}
	if err := Login(ctx, "http://"+host+"/", "alice", "wrong"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("token, wrong password: %v", err)
	}

	basic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "bob" || p != "pw" {
			w.Header().Set("Www-Authenticate", `Basic realm="test"`)
			w.WriteHeader(401)
		}
	}))
	defer basic.Close()
	host = strings.TrimPrefix(basic.URL, "http://")
	if err := Login(ctx, host, "bob", "pw"); err != nil {
		t.Errorf("basic: %v", err)
	}
	if err := Login(ctx, host, "bob", "no"); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("basic, wrong password: %v", err)
	}

	open := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer open.Close()
	if err := Login(ctx, strings.TrimPrefix(open.URL, "http://"), "anyone", "x"); err != nil {
		t.Errorf("open: %v", err)
	}
}

func TestRegistryHost(t *testing.T) {
	for in, want := range map[string]string{
		"":                            "registry-1.docker.io",
		"https://index.docker.io/v1/": "registry-1.docker.io",
		"docker.io":                   "registry-1.docker.io",
		"ghcr.io":                     "ghcr.io",
		"https://ghcr.io":             "ghcr.io",
		"localhost:5000":              "localhost:5000",
	} {
		if got := RegistryHost(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
