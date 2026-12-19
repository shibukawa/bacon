package monitor

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

type fakeOption struct {
	value string
	fixed string
}

func (o *fakeOption) Status() OptionStatus {
	return OptionStatus{Name: "traces", Title: "Traces", Kind: "text", Value: o.value, Applies: "Now", Fixed: o.fixed}
}

func (o *fakeOption) Set(v string) error {
	if strings.Contains(v, " ") {
		return errors.New("no spaces")
	}
	o.value = v
	return nil
}

func TestOptionsAndProjects(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{ID: "sha256:" + container.NewID(), Names: []string{image.NormalizeName("img")}, RawConfig: []byte("{}")}
	if err := store.Save(im); err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	engine := api.NewServer(d)
	for name, body := range map[string]string{
		"shop-web-1": `{"Image":"img","Labels":{"com.docker.compose.project":"shop","com.docker.compose.service":"web"}}`,
		"shop-db-1":  `{"Image":"img","Labels":{"com.docker.compose.project":"shop","com.docker.compose.service":"db"}}`,
		"alone":      `{"Image":"img"}`,
	} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest("POST", "http://localhost/containers/create?name="+name, strings.NewReader(body)))
		if w.Code != 201 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	s := New(d)
	opt := &fakeOption{value: "a"}
	s.Options = []Option{opt}
	own := map[string]string{"Origin": "http://127.0.0.1:2370", "Sec-Fetch-Site": "same-origin"}
	do := func(method, path, body string, header map[string]string, view bool) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1:2370"+path, strings.NewReader(body))
		token, h := s.Token, s.ServeHTTP
		if view {
			token, h = s.ViewToken, s.Viewer().ServeHTTP
		}
		r.Header.Set("Authorization", "Bearer "+token)
		for k, v := range header {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h(w, r)
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}

	code, v := do("GET", "/api/settings", "", nil, false)
	if opts, _ := v["Options"].([]any); code != 200 || len(opts) != 1 || opts[0].(map[string]any)["Value"] != "a" {
		t.Errorf("settings: %d %v", code, v)
	}
	for _, c := range []struct {
		method, path, body string
		header             map[string]string
		view               bool
		code               int
	}{
		// Only the page itself changes something.
		{"POST", "/api/options/traces", `{"Value":"b"}`, nil, true, 403},
		{"POST", "/api/options/traces", `{"Value":"b"}`, map[string]string{"Origin": "http://evil.example"}, false, 403},
		{"POST", "/api/projects/shop/stop", "", map[string]string{"Sec-Fetch-Site": "cross-site"}, false, 403},
		{"DELETE", "/api/projects/shop", "", own, true, 403},
		// Wrong requests.
		{"POST", "/api/options/traces", `nonsense`, own, false, 400},
		{"POST", "/api/options/traces", `{"Value":"x y"}`, own, false, 400},
		{"POST", "/api/options/nothing", `{"Value":"b"}`, own, false, 404},
		{"POST", "/api/projects/shop/exec", "", own, false, 404},
		{"POST", "/api/projects/nothing/stop", "", own, false, 404},
	} {
		if got, v := do(c.method, c.path, c.body, c.header, c.view); got != c.code {
			t.Errorf("%s %s %s: %d %v, want %d", c.method, c.path, c.body, got, v, c.code)
		}
	}
	if opt.value != "a" || len(d.Containers()) != 3 {
		t.Fatal("something was changed")
	}

	if code, v := do("POST", "/api/options/traces", `{"Value":"  http://x  "}`, own, false); code != 200 || v["Value"] != "http://x" {
		t.Errorf("set: %d %v", code, v)
	}
	opt.fixed = "Set with a flag"
	if code, v := do("POST", "/api/options/traces", `{"Value":"c"}`, own, false); code != 409 || v["error"] != "Set with a flag" || opt.value != "http://x" {
		t.Errorf("fixed: %d %v", code, v)
	}

	// Containers that do not run are stopped at once.
	if code, v := do("POST", "/api/projects/shop/stop", "", own, false); code != 200 {
		t.Errorf("stop: %d %v", code, v)
	}
	code, v = do("DELETE", "/api/projects/shop", "", own, false)
	if code != 200 || mustJSON(v["Containers"]) != `["shop-db-1","shop-web-1"]` {
		t.Errorf("remove: %d %v", code, v)
	}
	if left := d.Containers(); len(left) != 1 || left[0].Name != "alone" {
		t.Errorf("left: %d containers", len(left))
	}
}

func TestPortViews(t *testing.T) {
	addrs := []hostAddr{{netip.MustParseAddr("192.168.1.15"), ""}, {netip.MustParseAddr("100.87.112.28"), "Tailscale"}}
	got := portViews([]api.Port{
		{Host: "0.0.0.0", HostPort: 8099, Container: 80, Proto: "tcp"},
		{Host: "127.0.0.1", HostPort: 8080, Container: 80, Proto: "tcp"},
	}, addrs)
	if !slices.Equal(got[0].Reach, []Reach{{"192.168.1.15:8099", ""}, {"100.87.112.28:8099", "Tailscale"}}) || got[1].Reach != nil {
		t.Errorf("%+v", got)
	}
	if physical("en0") != 0 || physical("Wi-Fi") != 0 || physical("eth1") != 0 || physical("bridge100") != 1 {
		t.Error("ranks of interfaces")
	}
	for _, a := range lanAddrs() {
		if !a.ip.Is4() || a.ip.IsLoopback() || a.ip.IsLinkLocalUnicast() || (a.via == "Tailscale") != tailscale.Contains(a.ip) {
			t.Errorf("address %+v", a)
		}
		t.Logf("%s %s", a.ip, a.via)
	}
}
