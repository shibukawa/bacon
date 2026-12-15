package api

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/shim"
)

func TestContainersOutliveDaemon(t *testing.T) {
	root := t.TempDir()
	store, err := image.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{ID: "sha256:" + container.NewID(), Names: []string{image.NormalizeName("img")}, RawConfig: []byte("{}")}
	im.Config.Config.Cmd = []string{"/prog"}
	if err := store.Save(im); err != nil {
		t.Fatal(err)
	}
	serve := func() *Server {
		t.Helper()
		d, err := NewDaemon(store)
		if err != nil {
			t.Fatal(err)
		}
		return NewServer(d)
	}
	end := func(s *Server) {
		t.Helper()
		if s.D.lock == nil {
			t.Fatal("the daemon does not own the containers")
		}
		s.D.lock.Close()
	}
	ids := func(s *Server) []string {
		out := []string{}
		for _, c := range call(t, s, "GET", "/containers/json?all=1", "", 200)["list"].([]any) {
			out = append(out, c.(map[string]any)["Names"].([]any)[0].(string))
		}
		slices.Sort(out)
		return out
	}

	s := serve()
	call(t, s, "POST", "/networks/create", `{"Name":"net","Labels":{"a":"b"}}`, 201)
	call(t, s, "POST", "/networks/create", `{"Name":"gone"}`, 201)
	call(t, s, "DELETE", "/networks/gone", "", 204)
	call(t, s, "POST", "/containers/create?name=first", `{"Image":"img","Entrypoint":[],"Cmd":["/x","y"],"Env":["A=b"],"Labels":{"l":"1"},"Tty":true,
		"HostConfig":{"Binds":["vol:/data:ro"],"NetworkMode":"net","PortBindings":{"80/tcp":[{"HostPort":"8080"}]},"ConsoleSize":[30,100]},
		"NetworkingConfig":{"EndpointsConfig":{"net":{"Aliases":["web"]}}}}`, 201)
	call(t, s, "POST", "/containers/first/rename?name=kept", "", 204)
	call(t, s, "POST", "/networks/bridge/connect", `{"Container":"kept"}`, 200)
	call(t, s, "POST", "/containers/create?name=temp", `{"Image":"img","HostConfig":{"AutoRemove":true}}`, 201)
	call(t, s, "POST", "/containers/create?name=ran", `{"Image":"img"}`, 201)
	call(t, s, "POST", "/containers/create?name=running", `{"Image":"img"}`, 201)
	set := func(name, state string, code int) {
		c, err := s.D.Lookup(name)
		if err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		c.state, c.exitCode, c.startedAt, c.finishedAt = state, code, time.Unix(1e9, 1), time.Unix(1e9+5, 2)
		c.health = &Health{Status: healthHealthy, Log: []HealthResult{{Output: "ok"}}}
		if err := c.saveLocked(); err != nil {
			t.Error(err)
		}
		c.mu.Unlock()
	}
	set("ran", "exited", 3)
	set("running", "running", 0)
	was := call(t, s, "GET", "/containers/kept/json", "", 200)
	ran := call(t, s, "GET", "/containers/ran/json", "", 200)
	net := call(t, s, "GET", "/networks/net", "", 200)

	// Another daemon leaves them alone, and nothing of it remains.
	s2 := serve()
	if got := ids(s2); len(got) != 0 || s2.D.lock != nil {
		t.Error("a second daemon has", got)
	}
	call(t, s2, "POST", "/containers/create?name=kept", `{"Image":"img"}`, 201)
	call(t, s2, "POST", "/networks/create", `{"Name":"other"}`, 201)

	end(s)
	// They do not depend on the image record.
	if err := store.Remove(im.ID); err != nil {
		t.Fatal(err)
	}
	s = serve()
	if got := ids(s); !slices.Equal(got, []string{"/kept", "/ran", "/running"}) {
		t.Fatal("containers:", got)
	}
	if got := call(t, s, "GET", "/containers/kept/json", "", 200); !reflect.DeepEqual(got, was) {
		t.Errorf("got  %v\nwant %v", got, was)
	}
	if got := call(t, s, "GET", "/containers/ran/json", "", 200); !reflect.DeepEqual(got, ran) {
		t.Errorf("got  %v\nwant %v", got, ran)
	}
	if got := call(t, s, "GET", "/networks/net", "", 200); !reflect.DeepEqual(got, net) {
		t.Errorf("got  %v\nwant %v", got, net)
	}
	if got := call(t, s, "GET", "/networks", "", 200)["list"].([]any); len(got) != 4 {
		t.Error("networks:", got)
	}
	st := call(t, s, "GET", "/containers/running/json", "", 200)["State"].(map[string]any)
	if st["Status"] != "exited" || st["ExitCode"] != float64(lostCode) || st["Error"] == "" ||
		st["Health"].(map[string]any)["Status"] != healthUnhealthy {
		t.Error("state of a container that ran:", st)
	}
	c, err := s.D.Lookup("kept")
	if err != nil {
		t.Fatal(err)
	}
	if c.rows != 30 || c.cols != 100 || c.Config.Entrypoint == nil {
		t.Error("console size or entrypoint lost:", c.rows, c.cols, c.Config.Entrypoint)
	}
	call(t, s, "DELETE", "/volumes/vol", "", 409)

	// Removed ones are gone for good, also while another process has their
	// files for a moment.
	dir := filepath.Join(root, "containers", c.ID)
	l, err := shim.Lock(filepath.Join(dir, "lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { l.Close() })
	call(t, s, "DELETE", "/containers/kept", "", 204)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("files left:", err)
	}
	call(t, s, "DELETE", "/volumes/vol", "", 204)
	end(s)
	s = serve()
	if got := ids(s); !slices.Equal(got, []string{"/ran", "/running"}) {
		t.Error("containers:", got)
	}
	end(s)
}
