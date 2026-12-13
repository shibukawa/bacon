//go:build windows

package api

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/shibukawa/tct/internal/image"
)

func TestRefusesWebPages(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	s.Host = "build.example"
	pc, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		host, header, value string
		code                int
	}{
		// Docker clients.
		{"127.0.0.1:2375", "", "", 201},
		{"localhost:2375", "", "", 201},
		{"LOCALHOST", "", "", 201},
		{"[::1]:2375", "", "", 201},
		{"192.168.1.2:2375", "", "", 201},
		{"api.moby.localhost", "", "", 201},
		{"docker", "", "", 201},
		{"", "", "", 201},
		{"build.example:2375", "", "", 201},
		{pc + ":2375", "", "", 201},
		// The address bar.
		{"127.0.0.1:2375", "Sec-Fetch-Site", "none", 201},
		// Pages.
		{"127.0.0.1:2375", "Origin", "http://evil.example", 403},
		{"127.0.0.1:2375", "Origin", "null", 403},
		{"127.0.0.1:2375", "Origin", "http://127.0.0.1:8080", 403},
		{"127.0.0.1:2375", "Sec-Fetch-Site", "cross-site", 403},
		{"127.0.0.1:2375", "Sec-Fetch-Site", "same-site", 403},
		{"127.0.0.1:2375", "Sec-Fetch-Site", "same-origin", 403},
		// DNS rebinding.
		{"evil.example:2375", "", "", 403},
		{"evil.example.:2375", "", "", 403},
		{"localhost.evil.example", "", "", 403},
		{"evillocalhost", "", "", 403},
		{"127.0.0.1.evil.example:2375", "", "", 403},
	} {
		r := httptest.NewRequest("POST", "/v1.47/volumes/create", strings.NewReader(`{"Name":"v"}`))
		r.Host = c.host
		if c.header != "" {
			r.Header.Set(c.header, c.value)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("Host %q, %s %q: status %d, want %d", c.host, c.header, c.value, w.Code, c.code)
		}
		_, err := d.volume("v")
		if made := err == nil; made != (c.code == 201) {
			t.Errorf("Host %q, %s %q: volume exists: %v", c.host, c.header, c.value, made)
		} else if made {
			call(t, s, "DELETE", "/volumes/v", "", 204)
		}
	}
}
