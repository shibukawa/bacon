package api

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestIsRyuk(t *testing.T) {
	for ref, want := range map[string]bool{
		"testcontainers/ryuk:0.14.0":                     true,
		"testcontainers/ryuk":                            true,
		"docker.io/testcontainers/ryuk:0.11.0":           true,
		"mirror.example:5000/testcontainers/ryuk:0.14.0": true,
		"testcontainers/ryuk@sha256:abcd":                true,
		"testcontainers/ryukx:1":                         false,
		"evil/testcontainers-ryuk:1":                     false,
		"redis:alpine":                                   false,
	} {
		if got := isRyuk(ref); got != want {
			t.Errorf("isRyuk(%q) = %v", ref, got)
		}
	}
}

func TestWithoutDockerSocket(t *testing.T) {
	h := HostConfig{
		Binds:  []string{"/tmp/x/docker.sock:/var/run/docker.sock", "/data:/data", "/s:/var/run/docker.sock:rw"},
		Mounts: []Mount{{Type: "bind", Source: "/s", Target: "/var/run/docker.sock"}, {Type: "volume", Source: "v", Target: "/v"}},
	}
	if !withoutDockerSocket(&h) {
		t.Fatal("no socket found")
	}
	if !slices.Equal(h.Binds, []string{"/data:/data"}) || len(h.Mounts) != 1 || h.Mounts[0].Target != "/v" {
		t.Errorf("left: %v %v", h.Binds, h.Mounts)
	}
	if withoutDockerSocket(&h) {
		t.Error("found a socket twice")
	}
}

// reaperGet sends a request to the API for Ryuk.
func reaperGet(t *testing.T, base, method, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, base+path, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestReaperAPI(t *testing.T) {
	s := testServer(t, t.TempDir())
	d := s.D
	cfg := ContainerConfig{Image: "testcontainers/ryuk:0.14.0", Env: []string{"DOCKER_HOST=unix:///elsewhere", "RYUK_VERBOSE=true"}}
	host := HostConfig{Binds: []string{"/tmp/x/docker.sock:/var/run/docker.sock"}}
	token, err := d.asRyuk(&cfg, &host)
	if err != nil || token == "" {
		t.Fatalf("not taken as Ryuk: %q %v", token, err)
	}
	defer d.reaper.ln.Close()
	if len(host.Binds) != 0 || len(cfg.Env) != 2 || cfg.Env[0] != "RYUK_VERBOSE=true" || !strings.HasSuffix(cfg.Env[1], "/"+token) {
		t.Fatalf("config: %v %v", host.Binds, cfg.Env)
	}
	port := strings.TrimSuffix(strings.TrimPrefix(cfg.Env[1], "DOCKER_HOST=tcp://host.docker.internal:"), "/"+token)
	root := "http://127.0.0.1:" + port
	base := root + "/" + token

	// Until the container exists, the secret opens nothing.
	if code, _ := reaperGet(t, base, "GET", "/_ping"); code != 404 {
		t.Errorf("before the container: %d", code)
	}
	ryuk := addCtr(t, s, "r", HostConfig{}, NetworkingConfig{})
	d.reaper.bind(token, ryuk.ID)

	tc := addCtr(t, s, "t", HostConfig{}, NetworkingConfig{})
	tc.Config.Labels = map[string]string{"org.testcontainers.sessionId": "s1"}
	addCtr(t, s, "u", HostConfig{}, NetworkingConfig{}) // the user's own

	for _, c := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/_ping", 200},
		{"HEAD", "/v1.44/_ping", 200},
		{"GET", "/v1.44/version", 200},
		{"POST", "/v1.44/containers/create", 403},
		{"POST", "/v1.44/containers/" + tc.ID + "/start", 403},
		{"GET", "/v1.44/containers/" + tc.ID + "/json", 403},
		{"GET", "/v1.44/info", 403},
		{"DELETE", "/v1.44/containers/" + strings.Repeat("u", 64) + "?force=1", 403},
		{"DELETE", "/v1.44/containers/" + tc.ID + "?force=1", 204},
		{"DELETE", "/v1.44/containers/nosuch", 404},
	} {
		if code, body := reaperGet(t, base, c.method, c.path); code != c.code {
			t.Errorf("%s %s: %d, want %d: %s", c.method, c.path, code, c.code, body)
		}
	}
	if code, _ := reaperGet(t, root+"/"+strings.Repeat("0", len(token)), "GET", "/_ping"); code != 404 {
		t.Errorf("another secret: %d", code)
	}
	if code, _ := reaperGet(t, root, "GET", "/_ping"); code != 404 {
		t.Errorf("no secret: %d", code)
	}

	// Lists have only what Testcontainers created.
	tc = addCtr(t, s, "v", HostConfig{}, NetworkingConfig{})
	tc.Config.Labels = map[string]string{"org.testcontainers.session-id": "s1"} // of Node.js
	code, body := reaperGet(t, base, "GET", "/v1.44/containers/json?all=1")
	var list []map[string]any
	if err := json.Unmarshal([]byte(body), &list); err != nil || code != 200 {
		t.Fatalf("list: %d %s", code, body)
	}
	if len(list) != 1 || list[0]["Id"] != tc.ID {
		t.Errorf("list: %s", body)
	}
	call(t, s, "POST", "/volumes/create", `{"Name":"mine"}`, 201)
	call(t, s, "POST", "/volumes/create", `{"Name":"theirs","Labels":{"org.testcontainers":"true"}}`, 201)
	_, body = reaperGet(t, base, "GET", "/volumes")
	var vols struct{ Volumes []map[string]any }
	json.Unmarshal([]byte(body), &vols)
	if len(vols.Volumes) != 1 || vols.Volumes[0]["Name"] != "theirs" {
		t.Errorf("volumes: %s", body)
	}
	if code, _ := reaperGet(t, base, "DELETE", "/volumes/mine"); code != 403 {
		t.Errorf("removed the user's volume: %d", code)
	}

	// The secret ends with the container.
	if err := d.Remove(ryuk, true); err != nil {
		t.Fatal(err)
	}
	if code, _ := reaperGet(t, base, "GET", "/_ping"); code != 404 {
		t.Errorf("after the container: %d", code)
	}
}

func TestByTestcontainers(t *testing.T) {
	for _, c := range []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{"org.testcontainers.sessionId": "a"}, true},
		{map[string]string{"org.testcontainers.session-id": "a"}, true},
		{map[string]string{"org.testcontainers": "true"}, true},
		{map[string]string{"org.testcontainersx": "true", "com.docker.compose.project": "p"}, false},
		{nil, false},
	} {
		if got := byTestcontainers(c.labels); got != c.want {
			t.Errorf("%v: %v", c.labels, got)
		}
	}
}

func TestNotRyuk(t *testing.T) {
	d := testServer(t, t.TempDir()).D
	for _, c := range []struct {
		image string
		binds []string
	}{
		{"redis:alpine", []string{"/tmp/x/docker.sock:/var/run/docker.sock"}},
		{"testcontainers/ryuk:0.14.0", []string{"/data:/data"}},
	} {
		cfg, host := ContainerConfig{Image: c.image}, HostConfig{Binds: c.binds}
		if token, _ := d.asRyuk(&cfg, &host); token != "" || len(host.Binds) != 1 || len(cfg.Env) != 0 {
			t.Errorf("%s %v: changed to %v %v", c.image, c.binds, host.Binds, cfg.Env)
		}
	}
}
