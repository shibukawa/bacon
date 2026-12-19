package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

// testNested returns a container with a mount at /work, read-only at
// /work/ro, and its daemon.
func testNested(t *testing.T) (parent *Ctr, d *Daemon, work string) {
	t.Helper()
	work = t.TempDir()
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	up := &Daemon{Store: store, containers: map[string]*Ctr{}}
	parent = &Ctr{ID: strings.Repeat("ab", 32), Name: "dind", d: up, mounts: []mount{
		{Bind: container.Bind{Host: work, Guest: "/work"}},
		{Bind: container.Bind{Host: filepath.Join(work, "ro"), Guest: "/work/ro", ReadOnly: true}},
	}}
	parent.Host.Privileged = true
	up.containers[parent.ID] = parent
	if store, err = image.Open(up.nestedDir(parent.ID)); err != nil {
		t.Fatal(err)
	}
	if d, err = newDaemon(store, parent, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return parent, d, work
}

func TestNestedSources(t *testing.T) {
	parent, d, work := testNested(t)
	outside := t.TempDir()
	for _, dir := range []string{"app", "ro"} {
		if err := os.Mkdir(filepath.Join(work, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tr := d.translator(nil)
	for src, want := range map[string]string{
		"/work": work, "/work/app": filepath.Join(work, "app"), "/work/app/new/dir": filepath.Join(work, "app", "new", "dir"),
		"/var/run/docker.sock": "/var/run/docker.sock",
	} {
		if p, ro, err := tr(src); err != nil || p != want || ro {
			t.Errorf("%s: %s %v %v", src, p, ro, err)
		}
	}
	if _, ro, err := tr("/work/ro/x"); err != nil || !ro {
		t.Errorf("read-only mount: %v %v", ro, err)
	}
	// Neither files of the parent itself nor of the host, also if a container
	// of the daemon asks.
	inner := &Ctr{ID: "c", Name: "inner", d: d, mounts: []mount{{Bind: container.Bind{Host: filepath.Join(work, "app"), Guest: "/in"}}}}
	for _, src := range []string{"/etc", "/", outside, work, "/work/../etc", "relative"} {
		for _, tr := range []func(string) (string, bool, error){tr, d.translator(inner)} {
			if p, _, err := tr(src); err == nil {
				t.Errorf("%s: %s", src, p)
			}
		}
	}
	if p, _, err := d.translator(inner)("/in/x"); err != nil || p != filepath.Join(work, "app", "x") {
		t.Errorf("%s %v", p, err)
	}

	c := &Ctr{d: d, mounts: []mount{{Bind: container.Bind{Host: filepath.Join(work, "app"), Guest: "/x"}}}}
	if err := c.checkNestedMounts(); err != nil {
		t.Error(err)
	}
	// A program replaced the directory by a link after the check.
	if err := os.Remove(filepath.Join(work, "app")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "app")); err != nil {
		t.Skip("no symbolic links:", err)
	}
	for _, src := range []string{"/work/app", "/work/app/new"} {
		if p, _, err := tr(src); err == nil {
			t.Errorf("%s through a link: %s", src, p)
		}
	}
	if err := c.checkNestedMounts(); err == nil {
		t.Error("a link out of the mount was accepted at the start")
	}
	c.mounts[0].Host = filepath.Join(work, "ro")
	if err := c.checkNestedMounts(); err != nil { // writable by /work
		t.Error(err)
	}
	parent.mounts = parent.mounts[1:]
	if err := c.checkNestedMounts(); err == nil {
		t.Error("a read-only mount became writable")
	}
}

func TestNestedDevices(t *testing.T) {
	parent, d, _ := testNested(t)
	gpu := HostConfig{DeviceRequests: []DeviceRequest{{Capabilities: [][]string{{"gpu"}}}}}
	if err := d.checkNestedDevices(gpu); err == nil {
		t.Error("a GPU that the parent does not have")
	}
	parent.Host.DeviceRequests = gpu.DeviceRequests
	if err := d.checkNestedDevices(gpu); err != nil {
		t.Error(err)
	}
	if err := parent.d.checkNestedDevices(gpu); err != nil {
		t.Error(err)
	}
}

// The API of a container's daemon is reached by the names of the container.
func TestNestedHost(t *testing.T) {
	parent, d, _ := testNested(t)
	parent.ID = strings.Repeat("ab", 32)
	for _, x := range []struct {
		h      http.Handler
		origin string
		want   int
	}{{NewServer(d), "", 200}, {NewServer(parent.d), "", 403}, {NewServer(d), "http://page", 403}} {
		r := httptest.NewRequest("GET", "http://my-dind:2375/_ping", nil)
		if x.origin != "" {
			r.Header.Set("Origin", x.origin)
		}
		w := httptest.NewRecorder()
		x.h.ServeHTTP(w, r)
		if w.Code != x.want {
			t.Errorf("%d, want %d", w.Code, x.want)
		}
	}
}

func TestSweepNested(t *testing.T) {
	parent, _, _ := testNested(t)
	gone := parent.d.nestedDir(strings.Repeat("cd", 32))
	damaged := strings.Repeat("ef", 32)
	for _, p := range []string{gone, parent.d.nestedDir(damaged), filepath.Join(parent.d.Store.Root, "containers", damaged)} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	parent.d.sweepNested()
	if _, err := os.Stat(gone); err == nil {
		t.Error("the data of a removed container is left")
	}
	for _, id := range []string{parent.ID, damaged} {
		if _, err := os.Stat(parent.d.nestedDir(id)); err != nil {
			t.Error("data of an existing container:", err)
		}
	}
}
