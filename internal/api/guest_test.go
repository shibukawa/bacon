package api

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

func TestIsDockerSocket(t *testing.T) {
	root := t.TempDir()
	d := &Daemon{Store: &image.Store{Root: root}}
	for p, want := range map[string]bool{
		"/var/run/docker.sock": true, "//var/run/docker.sock": true, "/run/docker.sock": true,
		`\var\run\docker.sock`: true, filepath.Join(root, "docker.sock"): true,
		"/var/run": false, "/x/var/run/docker.sock": false, `C:\docker.sock`: false, "docker.sock": false,
		`C:\var\run\docker.sock`: runtime.GOOS == "windows",
	} {
		if got := d.isDockerSocket(p); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
}

func TestTranslateMounts(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	c := &Ctr{Name: "dev", d: &Daemon{Store: &image.Store{Root: t.TempDir()}}, mounts: []mount{
		{Bind: container.Bind{Host: src, Guest: "/work"}},
		{Bind: container.Bind{Host: data, Guest: "/work/data/", ReadOnly: true}, Volume: "v"},
		{Bind: container.Bind{Host: "/var/run/docker.sock", Guest: "/work/docker.sock"}, Socket: true},
	}}
	h := HostConfig{
		Binds: []string{
			"/work/app:/app", "/work:/w:ro", "/work/data/x:/x", "/work/data:/y:z", "/work/data/../q:/q",
			"vol:/vol", "/var/run/docker.sock:/var/run/docker.sock", src + ":/same",
		},
		Mounts: []Mount{{Type: "bind", Source: "/work/data", Target: "/d"}, {Type: "volume", Source: "v", Target: "/v"}},
	}
	if err := translateMounts(&h, c.translate); err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(src, "app") + ":/app", src + ":/w:ro", filepath.Join(data, "x") + ":/x:ro", data + ":/y:z,ro",
		filepath.Join(src, "q") + ":/q", "vol:/vol", "/var/run/docker.sock:/var/run/docker.sock", src + ":/same",
	}
	for i := range want {
		if h.Binds[i] != want[i] {
			t.Errorf("got %s, want %s", h.Binds[i], want[i])
		}
	}
	if m := h.Mounts; m[0].Source != data || !m[0].ReadOnly || m[1].Source != "v" || m[1].ReadOnly {
		t.Errorf("%+v", m)
	}
	own := HostConfig{Binds: []string{"/workspace-of-nobody/x:/x"}}
	if _, err := os.Stat("/workspace-of-nobody"); err != nil {
		if err := translateMounts(&own, c.translate); err == nil || !strings.Contains(err.Error(), "dev") {
			t.Error("files of the container itself:", err)
		}
	}
}
