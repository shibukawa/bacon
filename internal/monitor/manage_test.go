package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

type fakeFeature struct {
	on   bool
	fail error
}

func (f *fakeFeature) Status() FeatureStatus {
	st := FeatureStatus{Name: "names", Title: "Names", State: "off", Admin: true}
	if f.on {
		st.State = "on"
	}
	return st
}

func (f *fakeFeature) Set(_ context.Context, on bool) error {
	if f.fail != nil {
		return f.fail
	}
	f.on = on
	return nil
}

func TestChanges(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{ID: "sha256:" + container.NewID(), Names: []string{image.NormalizeName("img")}, RawConfig: []byte("{}"), Size: 5}
	if err := store.Save(im); err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	engine := api.NewServer(d)
	for path, body := range map[string]string{
		"/containers/create?name=web": `{"Image":"img","HostConfig":{"Binds":["data:/data"]}}`,
		"/volumes/create":             `{"Name":"spare"}`,
		"/networks/create":            `{"Name":"net"}`,
	} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest("POST", "http://localhost"+path, strings.NewReader(body)))
		if w.Code != 201 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	s := New(d)
	feature := &fakeFeature{}
	s.About, s.Features = About{Home: store.Root, Engine: "tcp://127.0.0.1:2375"}, []Feature{feature}

	type req struct {
		method, path string
		header       map[string]string
		view         bool
	}
	do := func(r req) (int, map[string]any) {
		t.Helper()
		hr := httptest.NewRequest(r.method, "http://127.0.0.1:2370"+r.path, nil)
		token, h := s.Token, http.Handler(s)
		if r.view {
			token, h = s.ViewToken, s.Viewer()
		}
		hr.Header.Set("Authorization", "Bearer "+token)
		for k, v := range r.header {
			hr.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, hr)
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}
	want := func(code int, r req) map[string]any {
		t.Helper()
		got, v := do(r)
		if got != code {
			t.Errorf("%s %s %v (view %v): %d %v, want %d", r.method, r.path, r.header, r.view, got, v, code)
		}
		return v
	}
	names := func(v map[string]any, list string) string {
		out := []string{}
		for _, e := range v[list].([]any) {
			m := e.(map[string]any)
			if n, ok := m["Name"].(string); ok {
				out = append(out, n)
			} else {
				out = append(out, strings.Join(strings.Fields(strings.Trim(strings.ReplaceAll(mustJSON(m["Names"]), `"`, ""), "[]")), ","))
			}
		}
		return strings.Join(out, " ")
	}

	// Lists are for everyone with a token; the settings only for this machine.
	for _, view := range []bool{false, true} {
		if got := names(want(200, req{"GET", "/api/images", nil, view}), "Images"); got != "img:latest" {
			t.Error("images:", got)
		}
		if got := names(want(200, req{"GET", "/api/volumes", nil, view}), "Volumes"); got != "data spare" {
			t.Error("volumes:", got)
		}
		if got := names(want(200, req{"GET", "/api/networks", nil, view}), "Networks"); !strings.HasPrefix(got, "net ") {
			t.Error("networks:", got)
		}
	}
	if v := want(200, req{"GET", "/api/settings", nil, false}); v["About"].(map[string]any)["Engine"] != "tcp://127.0.0.1:2375" || len(v["Features"].([]any)) != 1 {
		t.Error("settings:", v)
	}
	want(403, req{"GET", "/api/settings", nil, true})

	// Neither the page for other machines nor other pages change anything.
	own := map[string]string{"Origin": "http://127.0.0.1:2370", "Sec-Fetch-Site": "same-origin"}
	changes := []req{
		{method: "POST", path: "/api/containers/web/stop"},
		{method: "DELETE", path: "/api/containers/web"},
		{method: "POST", path: "/api/images/pull?ref=img"},
		{method: "POST", path: "/api/images/prune?all=1"},
		{method: "DELETE", path: "/api/images?ref=img&force=1"},
		{method: "DELETE", path: "/api/volumes/spare"},
		{method: "DELETE", path: "/api/networks/net"},
		{method: "POST", path: "/api/settings/names?on=1"},
	}
	for _, c := range changes {
		c.view = true
		want(403, c)
		c.header = own
		want(403, c)
		c.view = false
		for _, h := range []map[string]string{
			{"Origin": "http://evil.example"},
			{"Origin": "http://127.0.0.1:8080"},
			{"Origin": "null"},
			{"Sec-Fetch-Site": "cross-site"},
			{"Sec-Fetch-Site": "same-site", "Origin": "http://127.0.0.1:2370"},
		} {
			c.header = h
			want(403, c)
		}
	}
	if feature.on || len(d.Containers()) != 1 || len(d.Volumes()) != 2 {
		t.Fatal("something was changed")
	}

	// The page itself, and programs with the token.
	want(400, req{"POST", "/api/images/pull", own, false})
	want(400, req{"POST", "/api/images/pull?ref=a%20b", own, false})
	want(400, req{"DELETE", "/api/images", own, false})
	want(404, req{"DELETE", "/api/images?ref=nothing", own, false})
	want(409, req{"DELETE", "/api/images?ref=img", own, false}) // web was made from it
	want(409, req{"DELETE", "/api/volumes/data", own, false})   // web mounts it
	want(404, req{"DELETE", "/api/volumes/nothing", own, false})
	want(403, req{"DELETE", "/api/networks/bridge", own, false})
	want(404, req{"POST", "/api/containers/web/exec", own, false})
	want(404, req{"POST", "/api/containers/nothing/stop", own, false})
	if v := want(200, req{"POST", "/api/containers/web/stop", own, false}); v["State"] != "created" {
		t.Error("stopping a container that does not run:", v)
	}
	want(200, req{"DELETE", "/api/volumes/spare", own, false})
	want(200, req{"DELETE", "/api/networks/net", nil, false})
	want(200, req{"DELETE", "/api/containers/web", own, false})
	want(404, req{"DELETE", "/api/containers/web", own, false})
	want(200, req{"DELETE", "/api/volumes/data", own, false})
	if v := want(200, req{"POST", "/api/images/prune?all=1", own, false}); v["Images"] != 1.0 {
		t.Error("pruning:", v)
	}
	if got := names(want(200, req{"GET", "/api/images", nil, false}), "Images") + names(want(200, req{"GET", "/api/volumes", nil, false}), "Volumes"); got != "" {
		t.Error("left:", got)
	}

	want(400, req{"POST", "/api/settings/names", own, false})
	want(404, req{"POST", "/api/settings/nothing?on=1", own, false})
	if v := want(200, req{"POST", "/api/settings/names?on=1", own, false}); v["State"] != "on" || !feature.on {
		t.Error("turning on:", v)
	}
	feature.fail = errors.New("the administrator said no")
	if v := want(409, req{"POST", "/api/settings/names?on=0", own, false}); v["error"] != "the administrator said no" || !feature.on {
		t.Error("a refused change:", v)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestOwnPage(t *testing.T) {
	for _, c := range []struct {
		host, origin, site string
		ok                 bool
	}{
		{"127.0.0.1:2370", "", "", true}, // not a browser
		{"127.0.0.1:2370", "http://127.0.0.1:2370", "same-origin", true},
		{"localhost:2370", "http://localhost:2370", "", true},
		{"[::1]:2370", "http://[::1]:2370", "same-origin", true},
		{"127.0.0.1:2370", "http://localhost:2370", "", false},
		{"127.0.0.1:2370", "http://127.0.0.1", "", false},
		{"127.0.0.1:2370", "http://127.0.0.1:2371", "", false},
		{"127.0.0.1:2370", "null", "", false},
		{"127.0.0.1:2370", "", "none", false}, // an address that the user entered changes nothing
		{"127.0.0.1:2370", "", "cross-site", false},
	} {
		r := httptest.NewRequest("POST", "http://x/api/images/prune", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		if ownPage(r) != c.ok {
			t.Errorf("host %s, origin %q, site %q: %v", c.host, c.origin, c.site, !c.ok)
		}
	}
}
