package api

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

// What the monitor shows of health checks. docker inspect has only the last
// five runs, and not why one failed.

// Outcomes of a health check.
const (
	CheckOK      = "ok"
	CheckExit    = "exit"    // an exit code other than 0
	CheckTimeout = "timeout" // killed
	CheckError   = "error"   // could not be started
)

// maxChecks limits the entries of checkLog. With maxHealthOutput that is less
// than 300 KB for a container.
const maxChecks = 60

// Check is a run of the health check, or several with the same outcome and
// nothing else in between.
type Check struct {
	Outcome  string
	Reason   string `json:",omitempty"` // in words, of a failure
	ExitCode int
	Output   string // of the last of the runs
	Varied   bool   `json:",omitempty"` // it was not the same in all of them
	Count    int
	First    time.Time // start of the first run
	Last     time.Time // and of the last
	Ms       float64   // duration of the last run
	MaxMs    float64
	Ignored  bool      `json:",omitempty"` // a failure in the start period, which does not count
	Status   string    `json:",omitempty"` // of the container since the first of the runs, if that changed it
	Run      time.Time // when the container was started
}

// probe is what is known about one run.
type probe struct {
	HealthResult
	outcome string
	output  string // of the command, without words of bacon
}

// checkLog keeps the latest checks, the oldest first. Ones that say more are
// kept for longer, see forget.
type checkLog struct {
	list    []Check
	dropped int // runs that are not in list any more
}

func (l *checkLog) add(c Check) {
	if n := len(l.list); n > 0 && l.list[n-1].same(&c) {
		p := &l.list[n-1]
		p.Varied = p.Varied || p.Output != c.Output
		p.Output, p.Last, p.Ms, p.MaxMs = c.Output, c.Last, c.Ms, max(p.MaxMs, c.MaxMs)
		p.Count += c.Count
		return
	}
	l.list = append(l.list, c)
	if len(l.list) > maxChecks {
		l.forget()
	}
}

// same reports whether the next check c can be counted with p. The output of
// a check that succeeds does not matter.
func (p *Check) same(c *Check) bool {
	return c.Status == "" && p.Run.Equal(c.Run) && p.Outcome == c.Outcome && p.ExitCode == c.ExitCode && p.Ignored == c.Ignored &&
		(c.Outcome == CheckOK || p.Output == c.Output || timeless(p.Output) == timeless(c.Output))
}

// times matches durations, dates and times of day, which differ between two
// messages that are otherwise the same.
var times = regexp.MustCompile(`\d{4}-\d\d-\d\dT?|\d+(:\d\d)+([.,]\d+)?|\d+(\.\d+)?\s?(ns|[uµ]s|ms|s|sec|seconds?|milliseconds?)\b`)

func timeless(s string) string { return times.ReplaceAllString(s, "#") }

// forget drops the oldest entry of the least useful kind: successes first,
// then failures, then those that changed the state. The last one always stays.
func (l *checkLog) forget() {
	old := l.list[:len(l.list)-1]
	i := slices.IndexFunc(old, func(c Check) bool { return c.Status == "" && c.Outcome == CheckOK })
	if i < 0 {
		i = slices.IndexFunc(old, func(c Check) bool { return c.Status == "" })
	}
	i = max(i, 0)
	l.dropped += l.list[i].Count
	l.list = slices.Delete(l.list, i, i+1)
}

// check describes a run for the log. status is the new one of the container,
// or "" if it stays.
func (p *probe) check(argv []string, timeout time.Duration, status string, ignored bool, run time.Time) Check {
	ms := float64(p.End.Sub(p.Start)) / float64(time.Millisecond)
	return Check{
		Outcome: p.outcome, Reason: p.reason(argv, timeout), ExitCode: p.ExitCode, Output: p.output, Count: 1,
		First: p.Start, Last: p.Start, Ms: ms, MaxMs: ms, Ignored: ignored, Status: status, Run: run,
	}
}

// reason says why the check failed.
func (p *probe) reason(argv []string, timeout time.Duration) string {
	switch p.outcome {
	case CheckTimeout:
		return fmt.Sprintf("timed out after %v", timeout)
	case CheckError:
		if len(argv) == 0 {
			return "no command"
		}
		if _, code := startError(fmt.Errorf("%s", p.Output)); code == 127 {
			return "command not found: " + argv[0]
		} else if code == 126 {
			return "not executable: " + argv[0]
		}
		return "could not be started"
	case CheckExit:
		// Other programs may use these codes for something else.
		if len(argv) > 0 && slices.Contains([]string{"sh", "ash", "bash", "dash"}, path.Base(argv[0])) {
			switch p.ExitCode {
			case 126:
				return "command not executable (exit code 126)"
			case 127:
				return "command not found (exit code 127)"
			}
		}
		return fmt.Sprintf("exit code %d", p.ExitCode)
	}
	return ""
}

// HealthInfo is the health check of a container and its latest runs.
type HealthInfo struct {
	Status        string // starting, healthy, unhealthy; none before the first start
	FailingStreak int
	Command       []string
	Shell         bool    // the last argument is a script
	Interval      float64 // in seconds, like those that follow
	Timeout       float64
	StartPeriod   float64
	StartInterval float64
	Retries       int
	Checks        []Check // the latest first
	Dropped       int     // older runs that are not in Checks
}

// HealthInfo returns nil for a container without a health check.
func (c *Ctr) HealthInfo() *HealthInfo {
	argv := c.healthArgv()
	if argv == nil {
		return nil
	}
	hc := c.Config.Healthcheck
	i := &HealthInfo{
		Command: argv, Shell: hc.Test[0] == "CMD-SHELL", Interval: orDefault(hc.Interval, defaultProbeInterval).Seconds(),
		Timeout: orDefault(hc.Timeout, defaultProbeTimeout).Seconds(), StartPeriod: hc.StartPeriod.Seconds(),
		StartInterval: orDefault(hc.StartInterval, defaultProbeStartInterval).Seconds(), Retries: healthRetries(hc), Checks: []Check{},
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	i.Status = c.healthStatusLocked()
	if c.health != nil {
		i.FailingStreak = c.health.FailingStreak
	}
	i.Checks = append(i.Checks, c.checks.list...)
	slices.Reverse(i.Checks)
	i.Dropped = c.checks.dropped
	return i
}

// healthArgv returns the command of the health check, or nil without one. It
// takes no locks.
func (c *Ctr) healthArgv() []string {
	return healthArgv(c.Config.Healthcheck, c.Image.Config.Config.Shell)
}

// HealthCommand returns the command of the health check as text. It takes no
// locks.
func (c *Ctr) HealthCommand() string { return strings.Join(c.healthArgv(), " ") }

// failingLocked returns why the last check failed, or "" if it did not or if
// that does not count. The caller holds c.mu.
func (c *Ctr) failingLocked() string {
	if n := len(c.checks.list); n > 0 && c.state == "running" && c.health != nil && c.health.FailingStreak > 0 {
		return c.checks.list[n-1].Reason
	}
	return ""
}

func healthRetries(hc *image.HealthConfig) int {
	if hc.Retries == 0 {
		return defaultProbeRetries
	}
	return hc.Retries
}
