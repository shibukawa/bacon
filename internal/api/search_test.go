package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

func TestSearch(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Host+" "+r.URL.String())
		mu.Unlock()
		if r.URL.Path != "/v1/search" {
			w.WriteHeader(404)
			return
		}
		u, p, _ := r.BasicAuth()
		fmt.Fprintf(w, `{"query":%q,"results":[
			{"name":"alpine","description":"official %s:%s","star_count":100,"is_official":true,"is_automated":false},
			{"name":"me/alpine-tools","description":"","star_count":2,"is_official":false,"is_automated":true},
			{"name":"you/alpine","description":"","star_count":7,"is_official":false,"is_automated":false}]}`, r.URL.Query().Get("q"), u, p)
	}))
	defer index.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) }))
	defer broken.Close()
	was := hubIndex
	hubIndex = index.URL
	defer func() { hubIndex = was; image.SetRegistryConfig(image.RegistryConfig{}) }()
	image.SetRegistryConfig(image.RegistryConfig{Mirrors: []string{broken.URL}})

	s := testServer(t, t.TempDir())
	names := func(path string) string {
		t.Helper()
		var out []string
		for _, e := range call(t, s, "GET", path, "", 200)["list"].([]any) {
			out = append(out, e.(map[string]any)["name"].(string))
		}
		return strings.Join(out, " ")
	}
	if got := names("/images/search?term=alpine"); got != "alpine me/alpine-tools you/alpine" {
		t.Errorf("all: %s", got)
	}
	f := url.QueryEscape(`{"is-official":["true"]}`)
	if got := names("/images/search?term=alpine&filters=" + f); got != "alpine" {
		t.Errorf("official: %s", got)
	}
	f = url.QueryEscape(`{"stars":["5"]}`)
	if got := names("/images/search?term=alpine&limit=1&filters=" + f); got != "alpine" {
		t.Errorf("stars and limit: %s", got)
	}
	if got := names("/images/search?term=docker.io/alpine"); got == "" {
		t.Error("docker.io/alpine found nothing")
	}
	mu.Lock()
	if len(asked) < 4 || !strings.Contains(asked[3], "q=alpine") {
		t.Errorf("index asked: %v", asked)
	}
	mu.Unlock()
	call(t, s, "GET", "/images/search?term=alpine&limit=0", "", 400)
	call(t, s, "GET", "/images/search?term=alpine&filters="+url.QueryEscape(`{"color":["red"]}`), "", 400)
	call(t, s, "GET", "/images/search", "", 400)

	// Another registry's index: the loopback address is insecure, so HTTP.
	host := strings.TrimPrefix(index.URL, "http://")
	if got := names("/images/search?term=" + host + "/tools"); got == "" {
		t.Error("search at another registry found nothing")
	}
	mu.Lock()
	if last := asked[len(asked)-1]; !strings.Contains(last, "q=tools") {
		t.Errorf("last request: %s", last)
	}
	mu.Unlock()
	image.SetRegistryConfig(image.RegistryConfig{})
	hubIndex = broken.URL
	call(t, s, "GET", "/images/search?term=alpine", "", 500)
}
