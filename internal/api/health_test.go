package api

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

func TestHealthRecord(t *testing.T) {
	start := time.Now()
	hc := &image.HealthConfig{Retries: 2, StartPeriod: 10 * time.Second}
	h := &Health{Status: healthStarting}
	for i, s := range []struct {
		at      time.Duration
		code    int
		status  string
		streak  int
		changed bool
	}{
		{1 * time.Second, 1, healthStarting, 0, false}, // within the start period
		{11 * time.Second, 1, healthStarting, 1, false},
		{12 * time.Second, -1, healthUnhealthy, 2, true},
		{13 * time.Second, 1, healthUnhealthy, 3, false},
		{14 * time.Second, 0, healthHealthy, 0, true},
		{15 * time.Second, 1, healthHealthy, 1, false},
		{16 * time.Second, 1, healthUnhealthy, 2, true},
	} {
		changed := h.record(HealthResult{Start: start.Add(s.at), ExitCode: s.code}, hc, start)
		if h.Status != s.status || h.FailingStreak != s.streak || changed != s.changed {
			t.Errorf("step %d: got %s/%d/%v, want %s/%d/%v", i, h.Status, h.FailingStreak, changed, s.status, s.streak, s.changed)
		}
	}
	if len(h.Log) != maxHealthLog || !h.Log[4].Start.Equal(start.Add(16*time.Second)) {
		t.Errorf("log keeps the wrong entries: %v", h.Log)
	}

	// Once healthy, failures count even inside the start period.
	h = &Health{Status: healthStarting}
	h.record(HealthResult{Start: start, ExitCode: 0}, hc, start)
	h.record(HealthResult{Start: start, ExitCode: 1}, hc, start)
	if h.FailingStreak != 1 {
		t.Errorf("streak = %d, want 1", h.FailingStreak)
	}
}

func TestMergeHealthcheck(t *testing.T) {
	img := &image.HealthConfig{Test: []string{"CMD", "a"}, Interval: time.Second, Retries: 5}
	if got := mergeHealthcheck(nil, img); !reflect.DeepEqual(got, img) {
		t.Errorf("nil user config: %v", got)
	}
	got := mergeHealthcheck(&image.HealthConfig{Interval: time.Minute}, img)
	want := &image.HealthConfig{Test: []string{"CMD", "a"}, Interval: time.Minute, Retries: 5}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := mergeHealthcheck(&image.HealthConfig{Test: []string{"NONE"}}, img); healthArgv(got, nil) != nil {
		t.Error("NONE must disable the image's check")
	}
}

func TestHealthArgv(t *testing.T) {
	for _, c := range []struct{ test, shell, want []string }{
		{nil, nil, nil},
		{[]string{"NONE"}, nil, nil},
		{[]string{"CMD", "a", "b"}, nil, []string{"a", "b"}},
		{[]string{"CMD-SHELL", "a b"}, nil, []string{"/bin/sh", "-c", "a b"}},
		{[]string{"CMD-SHELL", "a b"}, []string{"/bin/bash", "-ec"}, []string{"/bin/bash", "-ec", "a b"}},
	} {
		if got := healthArgv(&image.HealthConfig{Test: c.test}, c.shell); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: got %v, want %v", c.test, got, c.want)
		}
	}
}

func TestProbeDelay(t *testing.T) {
	hc := &image.HealthConfig{StartPeriod: time.Minute, StartInterval: time.Second}
	if d := probeDelay(hc, healthStarting, 0); d != time.Second {
		t.Errorf("start period: %v", d)
	}
	if d := probeDelay(hc, healthHealthy, 0); d != defaultProbeInterval {
		t.Errorf("healthy: %v", d)
	}
	if d := probeDelay(hc, healthStarting, 2*time.Minute); d != defaultProbeInterval {
		t.Errorf("after start period: %v", d)
	}
}

func TestValidateHealthcheck(t *testing.T) {
	if validateHealthcheck(nil) != nil || validateHealthcheck(&image.HealthConfig{Interval: time.Second}) != nil {
		t.Error("valid config rejected")
	}
	if validateHealthcheck(&image.HealthConfig{Timeout: 1}) == nil || validateHealthcheck(&image.HealthConfig{Retries: -1}) == nil {
		t.Error("invalid config accepted")
	}
}

func TestLimitedBuffer(t *testing.T) {
	var b limitedBuffer
	for i := 0; i < 3; i++ {
		if n, _ := b.Write(make([]byte, 3000)); n != 3000 {
			t.Fatalf("short write %d", n)
		}
	}
	if s := b.String(); len(s) != maxHealthOutput+3 || !strings.HasSuffix(s, "...") {
		t.Errorf("len %d", len(s))
	}
}

// matches reports whether docker ps shows the container with the filters.
func matches(t *testing.T, c *Ctr, f map[string][]string) bool {
	t.Helper()
	cf, err := (&Daemon{}).containerFilter(f)
	if err != nil {
		t.Fatal(err)
	}
	return cf.match(c)
}

func TestHealthFilter(t *testing.T) {
	c := &Ctr{health: &Health{Status: healthHealthy}}
	for in, want := range map[string]bool{
		`{"health":{"healthy":true}}`:   true,
		`{"health":{"unhealthy":true}}`: false,
		`{"health":["healthy"]}`:        true,
		`{"health":["none"]}`:           false,
	} {
		f, err := parseFilters(in)
		if err != nil || matches(t, c, f) != want {
			t.Errorf("%s: want %v (err %v)", in, want, err)
		}
	}
	if f, _ := parseFilters(`{"health":{"none":true}}`); !matches(t, &Ctr{}, f) {
		t.Error("a container without a check must match none")
	}
	if _, err := parseFilters("x"); err == nil {
		t.Error("bad filter accepted")
	}
}
