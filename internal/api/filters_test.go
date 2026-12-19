package api

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

func TestParseFilters(t *testing.T) {
	want := map[string][]string{"label": {"a=b"}}
	for _, s := range []string{`{"label":["a=b"]}`, `{"label":{"a=b":true}}`, `{"label":{"a=b":true,"c":false}}`} {
		if got, err := parseFilters(s); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %v", s, got, err)
		}
	}
	if _, err := parseFilters(`{"label":1}`); err == nil {
		t.Error("no error")
	}
}

func TestNextExit(t *testing.T) {
	c := &Ctr{exitCh: make(chan struct{})}
	ch := c.nextExitLocked()
	if ch != c.nextExitLocked() {
		t.Error("waiters of one run got different channels")
	}
	close(ch)
	if ch == c.nextExitLocked() {
		t.Error("the next run uses a closed channel")
	}
}

func TestClaimPorts(t *testing.T) {
	d := &Daemon{ports: map[string]string{}}
	a, b := &Ctr{ID: "a"}, &Ctr{ID: "b"}
	web := map[uint16]string{80: "127.0.0.1:8080", 443: "127.0.0.1:0"}
	dns := map[uint16]string{53: "127.0.0.1:8080"}
	if err := d.claimPorts(a, web, dns); err != nil {
		t.Fatal(err)
	}
	if err := d.claimPorts(b, map[uint16]string{80: "127.0.0.1:8081", 81: "127.0.0.1:8080"}, nil); err == nil {
		t.Error("port used twice")
	}
	if err := d.claimPorts(b, nil, dns); err == nil {
		t.Error("UDP port used twice")
	}
	d.releasePorts(a)
	if len(d.ports) != 0 {
		t.Error("left:", d.ports)
	}
	// A TCP port and a UDP port with the same number are two ports.
	if err := d.claimPorts(b, web, nil); err != nil {
		t.Error(err)
	}
	if err := d.claimPorts(a, nil, dns); err != nil {
		t.Error(err)
	}
	// Port 0 gets a free port when the container starts, as in Docker.
	zero := map[uint16]string{80: "127.0.0.1:0"}
	if err := d.claimPorts(a, zero, nil); err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(zero[80], ":0") || d.ports[zero[80]] != "a" {
		t.Errorf("port 0 became %q: %v", zero[80], d.ports)
	}
	zeroUDP := map[uint16]string{5353: "127.0.0.1:0"}
	if err := d.claimPorts(a, nil, zeroUDP); err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(zeroUDP[5353], ":0") || d.ports[zeroUDP[5353]+"/udp"] != "a" {
		t.Errorf("UDP port 0 became %q: %v", zeroUDP[5353], d.ports)
	}
}

func TestContainerLabelFilter(t *testing.T) {
	c := &Ctr{Name: "web", state: "running", Image: &image.Image{}, Config: ContainerConfig{Labels: map[string]string{"project": "a", "service": "web"}}}
	for _, tc := range []struct {
		f    map[string][]string
		want bool
	}{
		{map[string][]string{"label": {"project=a", "service"}}, true},
		{map[string][]string{"label": {"project=a", "service=db"}}, false}, // all must match
		{map[string][]string{"status": {"exited", "running"}}, true},       // one must match
		{map[string][]string{"status": {"exited"}}, false},
	} {
		if got := matches(t, c, tc.f); got != tc.want {
			t.Errorf("%v: %v", tc.f, got)
		}
	}
}

// TestContainerListFilters checks the filters of docker ps that look at
// more than labels, the limit, and that an unknown filter is an error.
func TestContainerListFilters(t *testing.T) {
	s := testServer(t, t.TempDir())
	call(t, s, "POST", "/networks/create", `{"Name":"backend"}`, 201)
	base := time.Now().Add(-time.Hour)
	web := addCtr(t, s, "w", HostConfig{PortBindings: map[string][]PortBinding{"80/tcp": {{HostPort: "8080"}}}}, NetworkingConfig{})
	db := addCtr(t, s, "d", HostConfig{NetworkMode: "backend", Binds: []string{"pgdata:/var/lib/postgresql/data"}}, NetworkingConfig{})
	job := addCtr(t, s, "j", HostConfig{}, NetworkingConfig{})
	for i, c := range []*Ctr{web, db, job} {
		c.Created = base.Add(time.Duration(i) * time.Minute)
		c.state = "created" // running would need a shim
	}
	web.Image.ID, web.Config.Image = "sha256:aaaa", "nginx"
	db.Config.ExposedPorts = map[string]struct{}{"5432/tcp": {}}
	job.state, job.exitCode = "exited", 3

	list := func(f string) []string {
		t.Helper()
		var out []string
		for _, e := range call(t, s, "GET", "/containers/json?all=1&"+f, "", 200)["list"].([]any) {
			out = append(out, e.(map[string]any)["Names"].([]any)[0].(string)[1:])
		}
		slices.Sort(out)
		return out
	}
	q := func(f string) string { return filters(f)[1:] }
	for f, want := range map[string][]string{
		q(`{"ancestor":["nginx"]}`):                  {"w"},
		q(`{"ancestor":["aaaa"]}`):                   {"w"},
		q(`{"network":["backend"]}`):                 {"d"},
		q(`{"volume":["pgdata"]}`):                   {"d"},
		q(`{"volume":["/var/lib/postgresql/data"]}`): {"d"},
		q(`{"publish":["80"]}`):                      {"w"},
		q(`{"publish":["70-90/tcp"]}`):               {"w"},
		q(`{"publish":["80/udp"]}`):                  nil,
		q(`{"expose":["5432"]}`):                     {"d"},
		q(`{"exited":["3"]}`):                        {"j"},
		q(`{"exited":["0"]}`):                        nil,
		q(`{"before":["d"]}`):                        {"w"},
		q(`{"since":["d"]}`):                         {"j"},
		q(`{"is-task":["false"]}`):                   {"d", "j", "w"},
		"limit=2":                                    {"d", "j"},
	} {
		if got := list(f); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", f, got, want)
		}
	}
	call(t, s, "GET", "/containers/json"+filters(`{"nope":["x"]}`), "", 400)
	call(t, s, "GET", "/containers/json"+filters(`{"status":["sleeping"]}`), "", 400)
	call(t, s, "GET", "/containers/json"+filters(`{"before":["missing"]}`), "", 404)
}

// TestContainersPruneFilters checks that docker container prune keeps
// what its filters keep.
func TestContainersPruneFilters(t *testing.T) {
	s := testServer(t, t.TempDir())
	old := addCtr(t, s, "o", HostConfig{}, NetworkingConfig{})
	fresh := addCtr(t, s, "f", HostConfig{}, NetworkingConfig{})
	kept := addCtr(t, s, "k", HostConfig{}, NetworkingConfig{})
	old.Created = time.Now().Add(-48 * time.Hour)
	fresh.Created = time.Now()
	kept.Created = time.Now().Add(-48 * time.Hour)
	kept.Config.Labels = map[string]string{"keep": ""}
	for _, c := range []*Ctr{old, fresh, kept} {
		c.state = "exited"
	}
	r := call(t, s, "POST", "/containers/prune"+filters(`{"until":["24h"],"label!":["keep"]}`), "", 200)
	if got := strs(r["ContainersDeleted"]); !slices.Equal(got, []string{old.ID}) {
		t.Errorf("deleted %v, want only the old one", got)
	}
	call(t, s, "POST", "/containers/prune"+filters(`{"name":["x"]}`), "", 400)
}
