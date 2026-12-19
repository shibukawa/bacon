package api

import (
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

func TestRestartPolicyWants(t *testing.T) {
	for _, c := range []struct {
		name    string
		max     int
		code    int
		stopped bool
		count   int
		want    bool
	}{
		{"", 0, 1, false, 0, false},
		{"no", 0, 1, false, 0, false},
		{"always", 0, 0, false, 0, true},
		{"always", 0, 0, true, 5, true}, // only asked when the daemon starts
		{"unless-stopped", 0, 0, false, 0, true},
		{"unless-stopped", 0, 0, true, 0, false},
		{"on-failure", 0, 0, false, 0, false},
		{"on-failure", 0, 1, false, 100, true},
		{"on-failure", 3, 1, false, 2, true},
		{"on-failure", 3, 1, false, 3, false},
	} {
		p := RestartPolicy{Name: c.name, MaximumRetryCount: c.max}
		if got := p.wants(c.code, c.stopped, c.count); got != c.want {
			t.Errorf("%+v.wants(%d, %v, %d) = %v", p, c.code, c.stopped, c.count, got)
		}
	}
}

func TestValidateRestartPolicy(t *testing.T) {
	for _, c := range []struct {
		p    RestartPolicy
		rm   bool
		fail bool
	}{
		{RestartPolicy{}, true, false},
		{RestartPolicy{Name: "no"}, true, false}, // what docker run --rm sends
		{RestartPolicy{Name: "always"}, false, false},
		{RestartPolicy{Name: "on-failure", MaximumRetryCount: 5}, false, false},
		{RestartPolicy{Name: "sometimes"}, false, true},
		{RestartPolicy{Name: "always", MaximumRetryCount: 5}, false, true},
		{RestartPolicy{Name: "on-failure", MaximumRetryCount: -1}, false, true},
		{RestartPolicy{Name: "unless-stopped"}, true, true},
	} {
		err := validateRestartPolicy(HostConfig{RestartPolicy: c.p, AutoRemove: c.rm})
		if (err != nil) != c.fail {
			t.Errorf("%+v, AutoRemove %v: %v", c.p, c.rm, err)
		}
	}
}

func TestRestartDelay(t *testing.T) {
	c := &Ctr{}
	run := func(d time.Duration) time.Duration {
		c.startedAt = time.Unix(1000, 0)
		c.finishedAt = c.startedAt.Add(d)
		return c.nextRestartDelayLocked()
	}
	want := restartMinDelay
	for range 12 {
		if got := run(time.Second); got != want {
			t.Fatalf("delay %v, want %v", got, want)
		}
		want = min(2*want, restartMaxDelay)
	}
	if got := run(restartResetAfter); got != restartMinDelay {
		t.Errorf("after a long run: %v", got)
	}
}

// restartingCtr returns a container that waits for its restart for a minute.
func restartingCtr(t *testing.T, s *Server, id string) *Ctr {
	t.Helper()
	c := addCtr(t, s, id, HostConfig{RestartPolicy: RestartPolicy{Name: "always"}}, NetworkingConfig{})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state, c.exitCh = "exited", make(chan struct{})
	c.restartDelay = restartMaxDelay
	if !c.scheduleRestartLocked(1) || c.state != "restarting" || c.restartTimer == nil {
		t.Fatalf("not restarting: %s", c.state)
	}
	return c
}

func TestRestartingStoppedByUser(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := restartingCtr(t, s, "a")
	st := call(t, s, "GET", "/containers/"+c.ID+"/json", "", 200)["State"].(map[string]any)
	if st["Status"] != "restarting" || st["Restarting"] != true || st["Running"] != true {
		t.Errorf("state: %v", st)
	}
	if l := call(t, s, "GET", "/containers/json", "", 200)["list"].([]any); len(l) != 1 {
		t.Errorf("docker ps lists %d containers", len(l))
	}
	call(t, s, "DELETE", "/containers/"+c.ID, "", 409)
	call(t, s, "POST", "/containers/"+c.ID+"/stop", "", 204)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != "exited" || !c.stopped || c.restartTimer != nil {
		t.Errorf("after stop: %s, stopped %v, timer %v", c.state, c.stopped, c.restartTimer)
	}
	if c.scheduleRestartLocked(1) {
		t.Error("a container stopped by a user restarts")
	}
}

func TestRestartingKilled(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := restartingCtr(t, s, "a")
	call(t, s, "POST", "/containers/"+c.ID+"/kill", "", 204)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != "exited" || !c.stopped || c.restartTimer != nil {
		t.Errorf("after kill: %s, stopped %v, timer %v", c.state, c.stopped, c.restartTimer)
	}
}

// Containers that bacon serve stops when it ends are not stopped by a user:
// the next bacon serve starts them again.
func TestStopAllKeepsPolicy(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := restartingCtr(t, s, "a")
	s.D.StopAll()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != "exited" || c.stopped || c.restartTimer != nil {
		t.Errorf("after StopAll: %s, stopped %v, timer %v", c.state, c.stopped, c.restartTimer)
	}
	if c.scheduleRestartLocked(1) {
		t.Error("restarts while the daemon ends")
	}
	if !c.Host.RestartPolicy.wants(c.exitCode, c.stopped, c.restarts) {
		t.Error("the next daemon would not start it")
	}
}

func TestRemoveRestarting(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := restartingCtr(t, s, "a")
	call(t, s, "DELETE", "/containers/"+c.ID+"?force=1", "", 204)
	if c.restartTimer != nil {
		t.Error("the restart still waits")
	}
}

func TestRestartPolicyKept(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{ID: "sha256:" + container.NewID(), Names: []string{image.NormalizeName("img")}, RawConfig: []byte("{}")}
	im.Config.Config.Cmd = []string{"/prog"}
	if err := store.Save(im); err != nil {
		t.Fatal(err)
	}
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(d)
	call(t, s, "POST", "/containers/create?name=x", `{"Image":"img","HostConfig":{"RestartPolicy":{"Name":"always","MaximumRetryCount":2}}}`, 400)
	call(t, s, "POST", "/containers/create?name=x", `{"Image":"img","HostConfig":{"RestartPolicy":{"Name":"always"},"AutoRemove":true}}`, 400)
	call(t, s, "POST", "/containers/create?name=x", `{"Image":"img","HostConfig":{"RestartPolicy":{"Name":"unless-stopped"}}}`, 201)
	c, err := d.Lookup("x")
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.state, c.exitCode, c.stopped, c.restarts = "restarting", 3, true, 4
	if err := c.saveLocked(); err != nil {
		t.Fatal(err)
	}
	c.mu.Unlock()
	d.lock.Close()

	d, err = NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.lock.Close()
	c, err = d.Lookup("x")
	if err != nil {
		t.Fatal(err)
	}
	if c.state != "exited" || c.exitCode != 3 || !c.stopped || c.restarts != 4 {
		t.Errorf("loaded: %s, code %d, stopped %v, restarts %d", c.state, c.exitCode, c.stopped, c.restarts)
	}
	if n := call(t, NewServer(d), "GET", "/containers/x/json", "", 200)["RestartCount"]; n != 4.0 {
		t.Errorf("RestartCount %v", n)
	}
}
