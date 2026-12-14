package localnames

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestRoutes(t *testing.T) {
	ports := func(p ...int) (out []Port) {
		for _, n := range p {
			out = append(out, Port{n, HostPort("", 10000+n)})
		}
		return
	}
	got := Routes([]Service{
		{Name: "Web", Ports: ports(9000, 80, 443)},                                // a usual port wins
		{Name: "api", Ports: ports(9229, 4000)},                                   // the lowest
		{Name: "db", Ports: nil},                                                  // not published: no name
		{Name: "admin", Port: 9000, Ports: ports(80, 9000)},                       // the label wins
		{Name: "wrong", Port: 1, Ports: ports(80)},                                // the label names what is not published
		{Name: "shop-web-1", Project: "shop", Service: "web", Ports: ports(3000)}, // "web" is a container
		{Name: "shop-cache-1", Project: "shop", Service: "cache", Ports: ports(8080)},
		{Name: "blog-app-1", Project: "blog", Service: "app", Ports: ports(8000)},
		{Name: "shop-app-1", Project: "shop", Service: "app", Ports: ports(5000)}, // "app" is in two projects
	})
	want := map[string]string{
		"web": "127.0.0.1:10080", "api": "127.0.0.1:14000", "admin": "127.0.0.1:19000",
		"shop-web-1": "127.0.0.1:13000", "web.shop": "127.0.0.1:13000",
		"shop-cache-1": "127.0.0.1:18080", "cache.shop": "127.0.0.1:18080", "cache": "127.0.0.1:18080",
		"blog-app-1": "127.0.0.1:18000", "app.blog": "127.0.0.1:18000",
		"shop-app-1": "127.0.0.1:15000", "app.shop": "127.0.0.1:15000",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("routes %v\nwant   %v", got, want)
	}
	for in, want := range map[string]string{"": "127.0.0.1:80", "0.0.0.0": "127.0.0.1:80", "::": "[::1]:80", "127.0.0.3": "127.0.0.3:80"} {
		if got := HostPort(in, 80); got != want {
			t.Errorf("published on %q: %s, want %s", in, got, want)
		}
	}
}

func TestRouter(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "web got "+r.Method+" "+r.URL.RequestURI()+" for "+r.Host+" from "+r.Header.Get("X-Forwarded-Host")+" "+r.Header.Get("X-Forwarded-Proto"))
	}))
	defer backend.Close()
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	dead.Close()
	asked := 0
	r := &Router{List: func() []Service {
		asked++
		return []Service{
			{Name: "web", Ports: []Port{{80, backend.Listener.Addr().String()}}},
			{Name: "<b>", Ports: []Port{{80, dead.Addr().String()}}},
		}
	}}
	for _, c := range []struct {
		host, path string
		code       int
		body       string
	}{
		{"web.bacon.local", "/a/b?c=d", 200, "web got GET /a/b?c=d for web.bacon.local from web.bacon.local http"},
		{"WEB.BACON.local.:80", "/", 200, "web got GET / for WEB.BACON.local.:80"},
		{"bacon.local", "/", 200, `<a href="http://web.bacon.local/">web.bacon.local</a>`},
		{"bacon.local", "/", 200, "&lt;b&gt;.bacon.local"}, // names are text
		{"other.bacon.local", "/", 404, "No running container answers at <code>other.bacon.local</code>"},
		{"<i>.bacon.local", "/", 404, "&lt;i&gt;.bacon.local"},
		{"<b>.bacon.local", "/", 502, "does not answer"},
		{"127.0.0.2", "/", 421, "names that end in .bacon.local"},
		{"bacon.local.evil.example", "/", 421, ""},
		{"evilbacon.local", "/", 421, ""},
	} {
		req := httptest.NewRequest("GET", "http://x"+c.path, nil)
		req.Host = c.host
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s%s: %d %q, want %d with %q", c.host, c.path, w.Code, w.Body, c.code, c.body)
		}
		if html := strings.HasPrefix(w.Header().Get("Content-Type"), "text/html"); html && (strings.Contains(w.Body.String(), "<b>") || strings.Contains(w.Body.String(), "<i>")) {
			t.Errorf("%s: a name became HTML: %s", c.host, w.Body)
		}
	}
	if asked != 1 {
		t.Errorf("the containers were listed %d times within a second", asked)
	}
}
