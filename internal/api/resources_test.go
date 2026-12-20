package api

import (
	"encoding/json"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

func testServer(t *testing.T, root string) *Server {
	t.Helper()
	return NewServer(&Daemon{
		Store: &image.Store{Root: root}, containers: map[string]*Ctr{}, execs: map[string]*Exec{},
		ports: map[string]string{}, networks: builtinNetworks(), ips: map[netip.Addr]*Ctr{}, events: newBroadcaster(),
	})
}

// call sends a request, checks the status and decodes the answer.
func call(t *testing.T, s *Server, method, path, body string, code int) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(method, "http://localhost/v1.47"+path, strings.NewReader(body)))
	if w.Code != code {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, code, w.Body)
	}
	var v any
	json.Unmarshal(w.Body.Bytes(), &v)
	if l, ok := v.([]any); ok {
		return map[string]any{"list": l}
	}
	m, _ := v.(map[string]any)
	return m
}

func names(v any) []string {
	out := []string{}
	for _, e := range v.([]any) {
		out = append(out, e.(map[string]any)["Name"].(string))
	}
	slices.Sort(out)
	return out
}

// addCtr registers a container like Daemon.Create, but without an image.
func addCtr(t *testing.T, s *Server, id string, host HostConfig, nc NetworkingConfig) *Ctr {
	t.Helper()
	d := s.D
	d.volMu.Lock()
	defer d.volMu.Unlock()
	mounts, err := d.resolveMountsLocked(host, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	c := &Ctr{d: d, ID: strings.Repeat(id, 64), Name: id, Host: host, mounts: mounts, nets: d.endpointsLocked(host, nc),
		Image: &image.Image{}, removed: make(chan struct{}), out: newLogBuffer()}
	d.containers[c.ID] = c
	return c
}

func TestVolumes(t *testing.T) {
	root := t.TempDir()
	s := testServer(t, root)
	call(t, s, "GET", "/volumes/p_data", "", 404)
	call(t, s, "POST", "/volumes/create", `{"Name":"p_data","Labels":{"project":"p","volume":"data"}}`, 201)
	call(t, s, "POST", "/volumes/create", `{"Name":"other"}`, 201)
	// Creating it again changes nothing, and labels outlive the daemon.
	call(t, s, "POST", "/volumes/create", `{"Name":"p_data","Labels":{"project":"q"}}`, 201)
	s = testServer(t, root)
	v := call(t, s, "GET", "/volumes/p_data", "", 200)
	if l := v["Labels"].(map[string]any); l["project"] != "p" || l["volume"] != "data" {
		t.Error("labels:", l)
	}
	// Names that differ in case only are one directory where the file
	// system ignores case (Windows, macOS), two elsewhere.
	all := []string{"old", "other", "p_data"}
	if caseInsensitive(t, root) {
		call(t, s, "POST", "/volumes/create", `{"Name":"P_DATA"}`, 409)
	} else {
		call(t, s, "POST", "/volumes/create", `{"Name":"P_DATA"}`, 201)
		all = []string{"P_DATA", "old", "other", "p_data"}
	}
	// A volume directory of an older version.
	os.MkdirAll(filepath.Join(root, "volumes", "old", "_data"), 0o755)
	call(t, s, "GET", "/volumes/old", "", 200)

	for f, want := range map[string][]string{
		`{}`: all,
		`{"label":{"project=p":true,"volume":true}}`:        {"p_data"},
		`{"label":["project=p"]}`:                           {"p_data"},
		`{"label":{"project=p":true,"volume=logs":true}}`:   {},
		`{"name":{"oth":true}}`:                             {"other"},
		`{"dangling":{"true":true},"name":{"p_data":true}}`: {"p_data"},
	} {
		got := names(call(t, s, "GET", "/volumes?filters="+url.QueryEscape(f), "", 200)["Volumes"])
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", f, got, want)
		}
	}
	call(t, s, "GET", "/volumes?filters="+url.QueryEscape(`{"nope":["x"]}`), "", 400)

	c := addCtr(t, s, "c", HostConfig{Binds: []string{"p_data:/data:ro"}}, NetworkingConfig{})
	call(t, s, "DELETE", "/volumes/p_data?force=1", "", 409)
	if err := s.D.Remove(c, false); err != nil {
		t.Fatal(err)
	}
	call(t, s, "DELETE", "/volumes/p_data", "", 204)
	call(t, s, "DELETE", "/volumes/p_data", "", 404)
	call(t, s, "DELETE", "/volumes/p_data?force=1", "", 204)
}

func TestVolumeNames(t *testing.T) {
	root := t.TempDir()
	s := testServer(t, root)
	call(t, s, "POST", "/volumes/create", `{"Name":"keep"}`, 201)
	bad := []string{"..", ".", `a\b`, "a/b", "keep."}
	if runtime.GOOS == "windows" {
		bad = append(bad, "NUL") // a device there
	}
	for _, n := range bad {
		b, _ := json.Marshal(map[string]string{"Name": n})
		call(t, s, "POST", "/volumes/create", string(b), 400)
		if err := s.D.removeVolume(n); !isNotFound(err) {
			t.Errorf("remove %q: %v", n, err)
		}
	}
	call(t, s, "GET", "/volumes/keep", "", 200)
}

func TestResolveMounts(t *testing.T) {
	root := t.TempDir()
	s := testServer(t, root)
	c := addCtr(t, s, "c", HostConfig{
		Binds: []string{"myvol:/data", `C:\src:/src:ro`, "/c/src:/src2"},
		Mounts: []Mount{
			{Type: "volume", Source: "second", Target: "/two", VolumeOptions: &VolumeOptions{Labels: map[string]string{"a": "b"}}},
			{Type: "volume", Target: "/anon"},
			{Type: "tmpfs", Target: "/tmp"},
		},
	}, NetworkingConfig{})
	spec, err := c.spec()
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Binds) != 5 {
		t.Fatal(spec.Binds)
	}
	data := func(n string) string { return filepath.Join(root, "volumes", n, "_data") }
	for i, want := range []string{data("myvol"), `C:\src`, "/c/src", data("second"), data(c.mounts[4].Volume)} {
		if spec.Binds[i].Host != want {
			t.Errorf("bind %d: %s, want %s", i, spec.Binds[i].Host, want)
		}
	}
	if b := spec.Binds[1]; !b.ReadOnly || b.Guest != "/src" {
		t.Error(b)
	}
	if fi, err := os.Stat(data("myvol")); err != nil || !fi.IsDir() {
		t.Error("not created:", err)
	}
	if v, err := s.D.volume("second"); err != nil || v.Labels["a"] != "b" {
		t.Error(v, err)
	}
	// Every start uses the same anonymous volume.
	if again, _ := c.spec(); again.Binds[4] != spec.Binds[4] {
		t.Error("anonymous volume changed")
	}
	if m := c.mountsInfo()[0]; m["Type"] != "volume" || m["Name"] != "myvol" || m["Destination"] != "/data" {
		t.Error(m)
	}
}

func TestNetworks(t *testing.T) {
	s := testServer(t, t.TempDir())
	call(t, s, "GET", "/networks/p_default", "", 404)
	id := call(t, s, "POST", "/networks/create", `{"Name":"p_default","Labels":{"project":"p","network":"default"}}`, 201)["Id"].(string)
	call(t, s, "POST", "/networks/create", `{"Name":"p_default"}`, 409)
	call(t, s, "POST", "/networks/create", `{"Name":""}`, 400)
	call(t, s, "POST", "/networks/create", `{"Name":"x`+strings.Repeat("y", 80)+`"}`, 201)
	for _, ref := range []string{"p_default", id, id[:12]} {
		n := call(t, s, "GET", "/networks/"+ref, "", 200)
		if n["Id"] != id || n["Driver"] != "bridge" || n["Labels"].(map[string]any)["project"] != "p" {
			t.Error(ref, n)
		}
	}
	for f, want := range map[string][]string{
		`{"label":{"project=p":true}}`:                           {"p_default"},
		`{"label":["project=p","network=default"]}`:              {"p_default"},
		`{"label":["project=p","network=x"]}`:                    {},
		`{"name":{"p_def":true}}`:                                {"p_default"},
		`{"type":["builtin"]}`:                                   {"bridge", "host", "none"},
		`{"driver":["null"]}`:                                    {"none"},
		`{"id":["` + id[:12] + `"]}`:                             {"p_default"},
		`{"name":{"bridge":true,"host":true},"scope":["local"]}`: {"bridge", "host"},
	} {
		got := names(call(t, s, "GET", "/networks?filters="+url.QueryEscape(f), "", 200)["list"])
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", f, got, want)
		}
	}
	call(t, s, "GET", "/networks?filters="+url.QueryEscape(`{"nope":["x"]}`), "", 400)
	call(t, s, "DELETE", "/networks/bridge", "", 403)
	call(t, s, "DELETE", "/networks/nope", "", 404)

	c := addCtr(t, s, "c", HostConfig{NetworkMode: "p_default"}, NetworkingConfig{
		EndpointsConfig: map[string]*EndpointConfig{"p_default": {Aliases: []string{"web"}}}})
	nets := c.networksInfo()
	if ep, _ := nets["p_default"].(map[string]any); len(nets) != 1 || ep["NetworkID"] != id {
		t.Error("container networks:", nets)
	}
	if err := s.D.attachNetworks(c); err != nil {
		t.Fatal(err)
	}
	if n := call(t, s, "GET", "/networks/p_default", "", 200); len(n["Containers"].(map[string]any)) != 1 {
		t.Error("containers:", n["Containers"])
	}
	call(t, s, "DELETE", "/networks/p_default", "", 403) // in use
	body := `{"Container":"` + c.ID + `"}`
	call(t, s, "POST", "/networks/bridge/connect", body, 200)
	call(t, s, "POST", "/networks/bridge/connect", body, 403)
	call(t, s, "POST", "/networks/bridge/disconnect", body, 200)
	call(t, s, "POST", "/networks/bridge/disconnect", body, 403)

	// A stopped container does not keep a network, but needs it to start.
	c.up.Store(false)
	call(t, s, "DELETE", "/networks/p_default", "", 204)
	call(t, s, "GET", "/networks/p_default", "", 404)
	if err := s.D.attachNetworks(c); !isNotFound(err) {
		t.Error("start without network:", err)
	}
	call(t, s, "POST", "/networks/create", `{"Name":"p_default"}`, 201)
	if err := s.D.attachNetworks(c); err != nil {
		t.Error("start with the network created again:", err)
	}
}

func TestDefaultNetworks(t *testing.T) {
	s := testServer(t, t.TempDir())
	for mode, want := range map[string]string{"": "bridge", "default": "bridge", "none": "none", "host": "host", "container:x": ""} {
		c := addCtr(t, s, "c", HostConfig{NetworkMode: mode}, NetworkingConfig{EndpointsConfig: map[string]*EndpointConfig{}})
		nets := c.networksInfo()
		if want == "" && len(nets) != 0 || want != "" && (len(nets) != 1 || nets[want] == nil) {
			t.Errorf("mode %q: %v", mode, nets)
		}
	}
}

// caseInsensitive reports whether the file system of dir ignores the case of names.
func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "case"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(filepath.Join(dir, "case"))
	_, err := os.Stat(filepath.Join(dir, "CASE"))
	return err == nil
}

func TestOTelEnv(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := addCtr(t, s, "o", HostConfig{}, NetworkingConfig{})
	sets := func() bool {
		t.Helper()
		spec, err := c.spec()
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(spec.DefaultEnv, "OTEL_SERVICE_NAME=o")
	}
	if sets() {
		t.Error("set without a receiver")
	}
	s.D.SetForwardTo("http://127.0.0.1:4318/v1/traces")
	if !sets() {
		t.Error("not set by default")
	}
	c.Config.Labels = map[string]string{"bacon.otel": "0"}
	if sets() {
		t.Error("set although the label is 0")
	}
	c.Config.Labels = nil
	c.Config.Env = []string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://collector:4318/v1/traces"}
	if sets() {
		t.Error("set although the user names a receiver")
	}
	c.Config.Env = nil
	c.Image.Config.Config.Env = []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4317"}
	if sets() {
		t.Error("set although the image names a receiver")
	}
}
