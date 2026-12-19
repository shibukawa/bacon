package api

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

func strs(v any) []string {
	out := []string{}
	for _, e := range v.([]any) {
		out = append(out, e.(string))
	}
	slices.Sort(out)
	return out
}

func filters(f string) string { return "?filters=" + url.QueryEscape(f) }

func TestVolumesPrune(t *testing.T) {
	root := t.TempDir()
	s := testServer(t, root)
	call(t, s, "POST", "/volumes/create", `{"Name":"named","Labels":{"keep":"no"}}`, 201)
	call(t, s, "POST", "/volumes/create", `{"Name":"kept","Labels":{"keep":"yes"}}`, 201)
	call(t, s, "POST", "/volumes/create", `{"Name":"used"}`, 201)
	addCtr(t, s, "a", HostConfig{Binds: []string{"used:/u"}, Mounts: []Mount{{Type: "volume", Target: "/anon-used"}}}, NetworkingConfig{})
	// An anonymous volume of a container that is gone, with a file in it.
	c := addCtr(t, s, "b", HostConfig{Mounts: []Mount{{Type: "volume", Target: "/data"}}}, NetworkingConfig{})
	anon := c.mounts[0].Volume
	if v, _ := s.D.volume(anon); v == nil {
		t.Fatal("no anonymous volume")
	} else if _, ok := v.Labels[anonymousLabel]; !ok {
		t.Errorf("labels of the anonymous volume: %v", v.Labels)
	}
	os.WriteFile(filepath.Join(c.mounts[0].Host, "f"), make([]byte, 1000), 0o644)
	s.D.mu.Lock()
	delete(s.D.containers, c.ID)
	s.D.mu.Unlock()

	// Without all, only the anonymous volume that nothing uses.
	r := call(t, s, "POST", "/volumes/prune", "", 200)
	if got := strs(r["VolumesDeleted"]); !slices.Equal(got, []string{anon}) || r["SpaceReclaimed"].(float64) != 1000 {
		t.Errorf("prune: %v", r)
	}
	call(t, s, "POST", "/volumes/prune"+filters(`{"nope":["x"]}`), "", 400)
	call(t, s, "POST", "/volumes/prune"+filters(`{"until":["1h"]}`), "", 400) // not a filter of volumes
	r = call(t, s, "POST", "/volumes/prune"+filters(`{"all":["true"],"label!":["keep=yes"]}`), "", 200)
	if got := strs(r["VolumesDeleted"]); !slices.Equal(got, []string{"named"}) {
		t.Errorf("prune all: %v", r)
	}
	left := names(call(t, s, "GET", "/volumes", "", 200)["Volumes"])
	if len(left) != 3 || !slices.Contains(left, "kept") || !slices.Contains(left, "used") {
		t.Errorf("left: %v", left)
	}
}

func TestNetworksPrune(t *testing.T) {
	s := testServer(t, t.TempDir())
	call(t, s, "POST", "/networks/create", `{"Name":"idle"}`, 201)
	call(t, s, "POST", "/networks/create", `{"Name":"labelled","Labels":{"keep":""}}`, 201)
	call(t, s, "POST", "/networks/create", `{"Name":"busy"}`, 201)
	c := addCtr(t, s, "a", HostConfig{NetworkMode: "busy"}, NetworkingConfig{})
	s.D.mu.Lock()
	c.up.Store(true)
	s.D.mu.Unlock()

	// Networks made in the future are kept by an until in the past.
	r := call(t, s, "POST", "/networks/prune"+filters(`{"until":["24h"]}`), "", 200)
	if got := strs(r["NetworksDeleted"]); len(got) != 0 {
		t.Errorf("until: %v", got)
	}
	r = call(t, s, "POST", "/networks/prune"+filters(`{"label!":["keep"]}`), "", 200)
	if got := strs(r["NetworksDeleted"]); !slices.Equal(got, []string{"idle"}) {
		t.Errorf("prune: %v", got)
	}
	left := names(call(t, s, "GET", "/networks", "", 200)["list"])
	if !slices.Equal(left, []string{"bridge", "busy", "host", "labelled", "none"}) {
		t.Errorf("left: %v", left)
	}
}

// TestRemoveVolumes checks that docker rm -v removes the container's
// anonymous volumes, and keeps named ones and those another container uses.
func TestRemoveVolumes(t *testing.T) {
	s := testServer(t, t.TempDir())
	shared := addCtr(t, s, "s", HostConfig{Mounts: []Mount{{Type: "volume", Target: "/shared"}}}, NetworkingConfig{})
	anonShared := shared.mounts[0].Volume
	c := addCtr(t, s, "c", HostConfig{
		Binds:  []string{"named:/named", anonShared + ":/also"},
		Mounts: []Mount{{Type: "volume", Target: "/anon"}},
	}, NetworkingConfig{})
	anon := c.mounts[2].Volume
	plain := addCtr(t, s, "p", HostConfig{Mounts: []Mount{{Type: "volume", Target: "/kept"}}}, NetworkingConfig{})
	kept := plain.mounts[0].Volume

	call(t, s, "DELETE", "/containers/"+c.ID+"?v=1", "", 204)
	call(t, s, "DELETE", "/containers/"+plain.ID, "", 204)
	left := names(call(t, s, "GET", "/volumes", "", 200)["Volumes"])
	want := []string{anonShared, kept, "named"}
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Errorf("volumes left: %v, want %v (not %s)", left, want, anon)
	}
}

// TestNetworkNone checks that --network none leaves only the loopback
// device, and publishes nothing.
func TestNetworkNone(t *testing.T) {
	s := testServer(t, t.TempDir())
	for mode, isolated := range map[string]bool{"none": true, "": false, "bridge": false} {
		c := addCtr(t, s, "n", HostConfig{NetworkMode: mode, PortBindings: map[string][]PortBinding{"80/tcp": {{HostPort: "8080"}}}}, NetworkingConfig{})
		spec, err := c.spec()
		if err != nil {
			t.Fatal(err)
		}
		if spec.NoNetwork != isolated || (len(spec.Publish) == 0) != isolated {
			t.Errorf("network %q: isolated %v, publish %v", mode, spec.NoNetwork, spec.Publish)
		}
	}
}

func TestParseUntil(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for s, want := range map[string]time.Time{
		"10m":                  now.Add(-10 * time.Minute),
		"1765000000":           time.Unix(1765000000, 0),
		"2026-12-01T00:00:00Z": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got, err := parseUntil(s, now); err != nil || !got.Equal(want) {
			t.Errorf("%s: %v, %v", s, got, err)
		}
	}
	if _, err := parseUntil("soon", now); err == nil {
		t.Error("soon")
	}
}

func TestSystemDF(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layer := func(n int) string {
		id := "sha256:" + container.NewID()
		os.MkdirAll(filepath.Dir(store.LayerPath(id)), 0o755)
		os.WriteFile(store.LayerPath(id), make([]byte, n), 0o644)
		return id
	}
	base, a, b := layer(100), layer(10), layer(20)
	save := func(name string, layers ...string) *image.Image {
		im := &image.Image{ID: "sha256:" + container.NewID(), Names: []string{image.NormalizeName(name)}}
		im.Config.RootFS.Type, im.Config.RootFS.DiffIDs = "layers", layers
		im.RawConfig, _ = json.Marshal(im.Config)
		if err := store.Save(im); err != nil {
			t.Fatal(err)
		}
		return im
	}
	save("one", base, a)
	save("two", base, b)
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	call(t, s, "POST", "/containers/create?name=web", `{"Image":"one","HostConfig":{"Binds":["data:/data"]}}`, 201)
	os.WriteFile(filepath.Join(store.Root, "volumes", "data", "_data", "f"), make([]byte, 7), 0o644)

	r := call(t, s, "GET", "/system/df", "", 200)
	if r["LayersSize"].(float64) != 130 {
		t.Errorf("LayersSize: %v", r["LayersSize"])
	}
	for _, e := range r["Images"].([]any) {
		im := e.(map[string]any)
		want := map[string][3]float64{"one:latest": {110, 100, 1}, "two:latest": {120, 100, 0}}[im["RepoTags"].([]any)[0].(string)]
		if got := [3]float64{im["Size"].(float64), im["SharedSize"].(float64), im["Containers"].(float64)}; got != want {
			t.Errorf("image %v: size, shared, containers %v, want %v", im["RepoTags"], got, want)
		}
	}
	if cs := r["Containers"].([]any); len(cs) != 1 || cs[0].(map[string]any)["Names"].([]any)[0] != "/web" {
		t.Errorf("containers: %v", cs)
	}
	vs := r["Volumes"].([]any)
	if len(vs) != 1 {
		t.Fatalf("volumes: %v", vs)
	}
	if u := vs[0].(map[string]any)["UsageData"].(map[string]any); u["Size"].(float64) != 7 || u["RefCount"].(float64) != 1 {
		t.Errorf("volume usage: %v", u)
	}
	if bc, ok := r["BuildCache"].([]any); !ok || bc == nil {
		t.Errorf("build cache: %v", r["BuildCache"])
	}

	r = call(t, s, "GET", "/system/df?type=volume", "", 200)
	if _, ok := r["Images"]; ok || r["Volumes"] == nil {
		t.Errorf("type=volume: %v", r)
	}
	call(t, s, "GET", "/system/df?type=nope", "", 400)
}
