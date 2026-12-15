package bacontest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestForkMakesTemplateOnce(t *testing.T) {
	f := newFake(t)
	var setups atomic.Int32
	tp := &Template{
		Name: "db", Image: "img", Env: map[string]string{"A": "b"}, Ports: []string{"5432"},
		Setup: func(ctx context.Context, c *Container) error {
			setups.Add(1)
			return c.CopyTo(ctx, "/seed/data.sql", []byte("insert"), 0o644)
		},
	}
	var forks []*Container
	t.Run("a", func(t *testing.T) { forks = append(forks, tp.Fork(t)) })
	t.Run("b", func(t *testing.T) {
		c := tp.Fork(t)
		forks = append(forks, c)
		if f.count(func(x *fakeCtr) bool { return x.ID == c.ID }) != 1 {
			t.Error("the copy does not run")
		}
	})
	if n := setups.Load(); n != 1 {
		t.Errorf("setup ran %d times", n)
	}
	if f.pulls != 1 {
		t.Errorf("%d pulls", f.pulls)
	}
	if forks[0].Addr("5432") == "" || forks[0].Addr("5432") == forks[1].Addr("5432/tcp") {
		t.Errorf("addresses %q and %q", forks[0].Addr("5432"), forks[1].Addr("5432"))
	}
	// The copies are gone with their tests; the template stays.
	if n := f.count(func(c *fakeCtr) bool { return c.ForkedOf != "" }); n != 0 {
		t.Errorf("%d copies left", n)
	}
	f.mu.Lock()
	var tmpl *fakeCtr
	for _, c := range f.ctrs {
		tmpl = c
	}
	f.mu.Unlock()
	if tmpl == nil || !strings.HasPrefix(tmpl.Name, "bacontest-db-") || strings.HasSuffix(tmpl.Name, "-making") ||
		tmpl.Labels["bacon.memfs"] != "1" || tmpl.Files["/seed/data.sql"] != "insert" || tmpl.Env[0] != "A=b" {
		t.Errorf("template %+v", tmpl)
	}
}

// Another test process finds the template that an earlier one made, and a
// change of the inputs makes a new one in place of the old.
func TestTemplateKept(t *testing.T) {
	f := newFake(t)
	seed := filepath.Join(t.TempDir(), "seed.sql")
	os.WriteFile(seed, []byte("one"), 0o644)
	setups := 0
	def := func() *Template {
		return &Template{Name: "db", Image: "img", Inputs: []string{seed}, Setup: func(context.Context, *Container) error { setups++; return nil }}
	}
	t.Run("first", func(t *testing.T) { def().Fork(t) })
	t.Run("again", func(t *testing.T) { def().Fork(t) })
	if setups != 1 {
		t.Errorf("setup ran %d times for the same inputs", setups)
	}
	os.WriteFile(seed, []byte("two"), 0o644)
	t.Run("changed", func(t *testing.T) { def().Fork(t) })
	if setups != 2 {
		t.Errorf("setup ran %d times after a change", setups)
	}
	if n := f.count(isTemplate); n != 1 {
		t.Errorf("%d templates", n)
	}
	tp := def()
	tp.Version = "2"
	t.Run("version", func(t *testing.T) { tp.Fork(t) })
	if setups != 3 {
		t.Errorf("setup ran %d times after a new version", setups)
	}
}

// Test processes that start together make the template once.
func TestTemplateProcesses(t *testing.T) {
	f := newFake(t)
	var setups atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		tp := &Template{Name: "db", Image: "img", Setup: func(context.Context, *Container) error {
			setups.Add(1)
			<-release
			return nil
		}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := tp.ForkContext(context.Background(), "p"+string(rune('0'+i)))
			if err != nil {
				t.Error(err)
				return
			}
			c.Remove(context.Background())
		}()
	}
	for setups.Load() == 0 {
	}
	close(release)
	wg.Wait()
	if n := setups.Load(); n != 1 {
		t.Errorf("setup ran %d times", n)
	}
	if n := f.count(isTemplate); n != 1 {
		t.Errorf("%d templates", n)
	}
}

// A test process that died while making the template left it behind.
func TestTemplateTakeOver(t *testing.T) {
	f := newFake(t)
	tp := &Template{Name: "db", Image: "img"}
	f.mu.Lock()
	f.images["img"] = "sha256:img"
	f.mu.Unlock()
	key, _ := tp.key("sha256:img")
	f.mu.Lock()
	left, _ := f.newCtrLocked("bacontest-db-" + key[:12] + "-making")
	left.Created = left.Created.Add(-time.Minute)
	f.mu.Unlock()
	tp.Fork(t)
	if n := f.count(func(c *fakeCtr) bool { return c.ID == left.ID }); n != 0 {
		t.Error("the container left behind is still there")
	}
}

func TestSetupFails(t *testing.T) {
	f := newFake(t)
	f.output = "FATAL: bad config\n"
	fails := true
	tp := &Template{Name: "db", Image: "img", Setup: func(context.Context, *Container) error {
		if fails {
			return errors.New("seed failed")
		}
		return nil
	}}
	_, err := tp.ForkContext(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "seed failed") || !strings.Contains(err.Error(), "FATAL: bad config") {
		t.Fatalf("error %v", err)
	}
	if n := f.count(func(*fakeCtr) bool { return true }); n != 0 {
		t.Errorf("%d containers left", n)
	}
	fails = false
	c, err := tp.ForkContext(context.Background(), "x")
	if err != nil {
		t.Fatal("not tried again:", err)
	}
	c.Remove(context.Background())
}

// A template that is gone, as after bacon serve ended, is made again.
func TestTemplateGone(t *testing.T) {
	f := newFake(t)
	setups := 0
	tp := &Template{Name: "db", Image: "img", Setup: func(context.Context, *Container) error { setups++; return nil }}
	tp.Fork(t)
	f.mu.Lock()
	for _, c := range f.ctrs {
		c.Running = false
	}
	f.mu.Unlock()
	if _, err := tp.ForkContext(context.Background(), "x"); err == nil {
		t.Fatal("forked a stopped template")
	}
	tp.Fork(t)
	if setups != 2 {
		t.Errorf("setup ran %d times", setups)
	}
}

func TestWaits(t *testing.T) {
	f := newFake(t)
	f.output = "starting\nready to accept connections\nrestarting\nready to accept connections\n"
	tries := 0
	f.exec = func(c *fakeCtr, cmd []string) (int, string) {
		if cmd[0] == "isready" {
			tries++
			if tries < 3 {
				return 1, "no"
			}
		}
		return 0, strings.Join(cmd, " ")
	}
	tp := &Template{Name: "db", Image: "img", Wait: ForAll(ForLog("ready to accept", 2), ForExec("isready"))}
	c := tp.Fork(t)
	if tries != 3 {
		t.Errorf("isready ran %d times", tries)
	}
	if out, err := c.MustExec(context.Background(), "echo", "hi"); err != nil || out != "echo hi" {
		t.Errorf("exec: %q, %v", out, err)
	}

	tp = &Template{Name: "db2", Image: "img", Wait: ForLog("ready to accept", 3)}
	if _, err := tp.ForkContext(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("waiting for a third line: %v", err)
	}
}

func TestNotBacon(t *testing.T) {
	f := newFake(t)
	f.notBacon = true
	if err := testEngine.checkBacon(context.Background()); err == nil || !strings.Contains(err.Error(), "not bacon") {
		t.Errorf("error %v", err)
	}
}

func TestPullFails(t *testing.T) {
	newFake(t)
	tp := &Template{Name: "db", Image: "missing"}
	if _, err := tp.ForkContext(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("error %v", err)
	}
}

func TestBadName(t *testing.T) {
	newFake(t)
	tp := &Template{Name: "a b", Image: "img"}
	if _, err := tp.ForkContext(context.Background(), "x"); err == nil {
		t.Error("no error")
	}
}

func TestPrune(t *testing.T) {
	f := newFake(t)
	tp := &Template{Name: "db", Image: "img"}
	if _, err := tp.ForkContext(context.Background(), "left"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	other, _ := f.newCtrLocked("other")
	f.mu.Unlock()
	if err := Prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.count(func(*fakeCtr) bool { return true }); n != 1 || f.ctrs[other.ID] == nil {
		t.Errorf("%d containers left", n)
	}
}

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"TestDB/insert_row":     "TestDB_insert_row",
		"//":                    "x",
		strings.Repeat("a", 60): strings.Repeat("a", 40),
	} {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q", in, got)
		}
	}
}
