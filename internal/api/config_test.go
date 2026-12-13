//go:build windows

package api

import (
	"encoding/json"
	"net/url"
	"path"
	"reflect"
	"slices"
	"testing"

	"github.com/shibukawa/tct/internal/image"
)

func testImage() *image.Image {
	im := &image.Image{ID: "sha256:1"}
	c := &im.Config.Config
	c.User, c.WorkingDir, c.StopSignal = "node", "/app", "SIGINT"
	c.Env = []string{"A=1", "B=2"}
	c.Entrypoint, c.Cmd = []string{"/entry"}, []string{"serve"}
	c.Labels = map[string]string{"devcontainer.metadata": `[{"remoteUser":"node"}]`, "x": "image"}
	c.ExposedPorts = map[string]struct{}{"80/tcp": {}}
	return im
}

func TestInspectShowsImageConfig(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := addCtr(t, s, "a", HostConfig{}, NetworkingConfig{})
	c.Image = testImage()
	c.Config = ContainerConfig{Env: []string{"B=3"}, Labels: map[string]string{"x": "container"}}
	cfg := call(t, s, "GET", "/containers/a/json", "", 200)["Config"].(map[string]any)
	for k, want := range map[string]any{
		"User": "node", "WorkingDir": "/app", "StopSignal": "SIGINT", "Env": []any{"B=3", "A=1"},
		"Entrypoint": []any{"/entry"}, "Cmd": []any{"serve"}, "ExposedPorts": map[string]any{"80/tcp": map[string]any{}},
		"Labels": map[string]any{"devcontainer.metadata": `[{"remoteUser":"node"}]`, "x": "container"},
	} {
		if !reflect.DeepEqual(cfg[k], want) {
			t.Errorf("%s: %v, want %v", k, cfg[k], want)
		}
	}
	if len(c.Config.Labels) != 1 || c.Config.User != "" {
		t.Error("the container's own settings changed:", c.Config)
	}
	// Another entrypoint drops the command of the image.
	c.Config.Entrypoint = []string{"/bin/sh"}
	if e := c.effective(); len(e.Cmd) != 0 || e.Entrypoint[0] != "/bin/sh" {
		t.Error(e.Entrypoint, e.Cmd)
	}
	for f, want := range map[string]int{`{"label":["x=container"]}`: 1, `{"label":["x=image"]}`: 0, `{"label":["devcontainer.metadata"]}`: 1} {
		l, _ := call(t, s, "GET", "/containers/json?all=1&filters="+url.QueryEscape(f), "", 200)["list"].([]any)
		if len(l) != want {
			t.Errorf("%s: %d containers", f, len(l))
		}
	}
}

func TestEventFilters(t *testing.T) {
	s := testServer(t, t.TempDir())
	ch := make(chan map[string]any, 10)
	s.D.events.subs[ch] = struct{}{}
	c := addCtr(t, s, "a", HostConfig{}, NetworkingConfig{})
	c.Image, c.Config = testImage(), ContainerConfig{Image: "app:latest", Labels: map[string]string{"folder": `C:\p`}}
	s.D.event("volume", "create", "v", nil)
	c.event("create", nil)
	c.event("start", nil)
	c.event("health_status: healthy", nil)
	c.event("die", map[string]string{"exitCode": "3"})
	var evs []map[string]any
	for range 5 {
		evs = append(evs, <-ch)
	}
	attrs := evs[4]["Actor"].(map[string]any)["Attributes"].(map[string]string)
	if attrs["exitCode"] != "3" || attrs["folder"] != `C:\p` || attrs["name"] != "a" || attrs["image"] != "app:latest" || evs[4]["from"] != "app:latest" {
		t.Error(attrs)
	}
	all := []string{"create", "start", "health_status: healthy", "die"}
	for f, want := range map[string][]string{
		``:                                    all, // and the volume
		`{"event":["start"]}`:                 {"start"},
		`{"event":{"start":true,"die":true}}`: {"start", "die"},
		`{"event":["health_status"]}`:         {"health_status: healthy"},
		`{"type":["container"]}`:              all,
		`{"container":["a"]}`:                 all,
		`{"container":["b"]}`:                 nil,
		`{"image":["app"]}`:                   all,
		`{"label":["folder=C:\\p"],"event":["start"]}`: {"start"},
		`{"label":["folder=C:\\p","y"]}`:               nil,
		`{"volume":["v"]}`:                             {"create"},
	} {
		filters, err := parseFilters(f)
		if err != nil {
			t.Fatal(f, err)
		}
		var got []string
		for _, ev := range evs {
			if matchEvent(ev, filters) && (f != "" || ev["Type"] == "container") {
				got = append(got, ev["Action"].(string))
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", f, got, want)
		}
	}
	call(t, s, "GET", "/events?filters="+url.QueryEscape(`{"nonsense":["x"]}`), "", 400)
	for _, ev := range evs {
		if _, err := json.Marshal(ev); err != nil {
			t.Error(err)
		}
	}
}

func TestArchiveErrors(t *testing.T) {
	s := testServer(t, t.TempDir())
	addCtr(t, s, "a", HostConfig{}, NetworkingConfig{})
	call(t, s, "GET", "/containers/b/archive?path=/x", "", 404)
	call(t, s, "GET", "/containers/a/archive", "", 400)
	call(t, s, "PUT", "/containers/a/archive", "", 400)
}

func TestProcessName(t *testing.T) {
	c := &Ctr{Image: &image.Image{Names: []string{"docker.io/library/node:22"}}, Config: ContainerConfig{Image: "node:22"}}
	if n := c.processName(); n != "node" {
		t.Error(n)
	}
	c.Config.Labels = map[string]string{"devcontainer.local_folder": `C:\p`}
	if n := c.processName(); n != "devcontainer--node" {
		t.Error(n)
	}
}

func TestRelativeTarget(t *testing.T) {
	for _, c := range [][3]string{
		{"/etc/os-release", "/usr/lib/os-release", "../usr/lib/os-release"},
		{"/usr/bin/awk", "/usr/bin/mawk", "../../usr/bin/mawk"},
		{"/bin", "/usr/bin", "usr/bin"},
		{"etc/x", "/", "../"},
	} {
		got := relativeTarget(c[0], c[1])
		if got != c[2] || path.Join(path.Dir("/"+c[0]), got) != c[1] {
			t.Errorf("%s -> %s: %s", c[0], c[1], got)
		}
	}
}
