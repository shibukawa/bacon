package api

import (
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/shim"
)

// Health check states and defaults, as in Docker.
const (
	healthNone      = "none"
	healthStarting  = "starting"
	healthHealthy   = "healthy"
	healthUnhealthy = "unhealthy"

	defaultProbeInterval      = 30 * time.Second
	defaultProbeTimeout       = 30 * time.Second
	defaultProbeStartInterval = 5 * time.Second
	defaultProbeRetries       = 3

	maxHealthLog    = 5
	maxHealthOutput = 4096
)

// Health is State.Health of docker inspect.
type Health struct {
	Status        string         `json:"Status"`
	FailingStreak int            `json:"FailingStreak"`
	Log           []HealthResult `json:"Log"`
}

// HealthResult is the outcome of one probe.
type HealthResult struct {
	Start    time.Time `json:"Start"`
	End      time.Time `json:"End"`
	ExitCode int       `json:"ExitCode"` // -1: timed out or could not run
	Output   string    `json:"Output"`
}

func (h *Health) snapshot() Health {
	s := *h
	s.Log = append([]HealthResult{}, h.Log...)
	return s
}

// record applies a probe result and reports whether the status changed.
func (h *Health) record(r HealthResult, hc *image.HealthConfig, startedAt time.Time) bool {
	old := h.Status
	h.Log = append(h.Log, r)
	if n := len(h.Log); n > maxHealthLog {
		h.Log = append([]HealthResult(nil), h.Log[n-maxHealthLog:]...)
	}
	if r.ExitCode == 0 {
		h.FailingStreak = 0
		h.Status = healthHealthy
	} else if h.Status != healthStarting || r.Start.Sub(startedAt) >= hc.StartPeriod {
		// Failures during the start period do not count.
		h.FailingStreak++
		if h.FailingStreak >= healthRetries(hc) {
			h.Status = healthUnhealthy
		}
	}
	return h.Status != old
}

func validateHealthcheck(hc *image.HealthConfig) error {
	if hc == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		d    time.Duration
	}{{"Interval", hc.Interval}, {"Timeout", hc.Timeout}, {"StartPeriod", hc.StartPeriod}, {"StartInterval", hc.StartInterval}} {
		if f.d != 0 && f.d < time.Millisecond {
			return fmt.Errorf("%s in Healthcheck cannot be less than 1ms", f.name)
		}
	}
	if hc.Retries < 0 {
		return fmt.Errorf("Retries in Healthcheck cannot be negative")
	}
	return nil
}

// mergeHealthcheck fills fields the user left unset from the image.
func mergeHealthcheck(user, img *image.HealthConfig) *image.HealthConfig {
	if user == nil {
		return img
	}
	m := *user
	if img == nil {
		return &m
	}
	if len(m.Test) == 0 {
		m.Test = img.Test
	}
	if m.Interval == 0 {
		m.Interval = img.Interval
	}
	if m.Timeout == 0 {
		m.Timeout = img.Timeout
	}
	if m.StartPeriod == 0 {
		m.StartPeriod = img.StartPeriod
	}
	if m.StartInterval == 0 {
		m.StartInterval = img.StartInterval
	}
	if m.Retries == 0 {
		m.Retries = img.Retries
	}
	return &m
}

// healthArgv returns the probe command, or nil if there is no health check.
func healthArgv(hc *image.HealthConfig, shell []string) []string {
	if hc == nil || len(hc.Test) == 0 {
		return nil
	}
	args := hc.Test[1:]
	switch hc.Test[0] {
	case "NONE":
		return nil
	case "CMD":
		return append([]string{}, args...) // empty: the probe fails to run
	case "CMD-SHELL":
		if len(shell) == 0 {
			shell = []string{"/bin/sh", "-c"}
		}
		return append(append([]string{}, shell...), args...)
	}
	return nil // unknown
}

func orDefault(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// probeDelay is the wait before the next probe.
func probeDelay(hc *image.HealthConfig, status string, sinceStart time.Duration) time.Duration {
	if status == healthStarting && sinceStart < hc.StartPeriod {
		return orDefault(hc.StartInterval, defaultProbeStartInterval)
	}
	return orDefault(hc.Interval, defaultProbeInterval)
}

func (c *Ctr) healthStatusLocked() string {
	if c.health == nil {
		return healthNone
	}
	return c.health.Status
}

// startHealthLocked begins probing the run that just started. The caller
// holds c.mu.
func (c *Ctr) startHealthLocked() {
	argv := c.healthArgv()
	if argv == nil {
		if hc := c.Config.Healthcheck; hc != nil && len(hc.Test) > 0 && hc.Test[0] != "NONE" {
			fmt.Fprintf(os.Stderr, "bacon: unknown healthcheck type %q (expected CMD, CMD-SHELL or NONE)\n", hc.Test[0])
		}
		return
	}
	if c.health == nil {
		c.health = &Health{}
	}
	c.health.Status, c.health.FailingStreak = healthStarting, 0
	go c.monitorHealth(c.shim, c.proc, argv, c.startedAt)
}

// monitorHealth probes the container until main, its main process, ends.
func (c *Ctr) monitorHealth(sh *shim.Shim, main *shim.Process, argv []string, startedAt time.Time) {
	hc := c.Config.Healthcheck
	status, timeout := healthStarting, orDefault(hc.Timeout, defaultProbeTimeout)
	for {
		select {
		case <-main.Ended():
			return
		case <-time.After(probeDelay(hc, status, time.Since(startedAt))):
		}
		c.mu.Lock()
		paused := c.paused
		c.mu.Unlock()
		if paused {
			continue
		}
		r := runProbe(sh, argv, timeout)
		if f := c.d.OnCheck; f != nil {
			f(c, r.Start, r.End)
		}
		c.mu.Lock()
		// The end of the container also ends a probe. That says nothing, and
		// the container may even run again by now.
		select {
		case <-main.Ended():
			c.mu.Unlock()
			return
		default:
		}
		streak := c.health.FailingStreak
		changed := c.health.record(r.HealthResult, hc, startedAt)
		status = c.health.Status
		news := ""
		if changed {
			news = status
		}
		c.checks.add(r.check(argv, timeout, news, r.ExitCode != 0 && c.health.FailingStreak == streak, startedAt))
		c.mu.Unlock()
		if changed {
			c.event("health_status: "+status, nil)
		}
	}
}

// runProbe runs one check.
func runProbe(sh *shim.Shim, argv []string, timeout time.Duration) probe {
	out := &limitedBuffer{}
	r := probe{HealthResult: HealthResult{Start: time.Now()}, outcome: CheckOK}
	p, err := sh.Exec(container.ExecSpec{Argv: argv, Stdout: out, Stderr: out})
	if err != nil {
		r.End, r.ExitCode, r.Output = time.Now(), -1, err.Error()
		said, _ := startError(err)
		r.outcome, r.output = CheckError, said.Error()
		return r
	}
	tm := time.NewTimer(timeout)
	defer tm.Stop()
	select {
	case <-p.Done():
		r.ExitCode, _ = p.Result()
		r.Output = out.String()
		r.output = r.Output
		if r.ExitCode != 0 {
			r.outcome = CheckExit
		}
	case <-tm.C:
		p.KillGroup()
		<-p.Done()
		r.ExitCode = -1
		r.outcome, r.output = CheckTimeout, out.String()
		r.Output = fmt.Sprintf("Health check exceeded timeout (%v)", timeout)
		if r.output != "" {
			r.Output += ": " + r.output
		}
	}
	r.End = time.Now()
	return r
}

// limitedBuffer keeps the first maxHealthOutput bytes written to it.
type limitedBuffer struct {
	mu        sync.Mutex
	b         []byte
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := maxHealthOutput - len(l.b); len(p) > room {
		l.b = append(l.b, p[:room]...)
		l.truncated = true
	} else {
		l.b = append(l.b, p...)
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.truncated {
		return string(l.b) + "..."
	}
	return string(l.b)
}
