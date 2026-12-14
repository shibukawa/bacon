package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

func check(i int, outcome, output, status string) Check {
	at := time.Unix(int64(i), 0)
	return Check{Outcome: outcome, Output: output, Status: status, Count: 1, First: at, Last: at, Ms: float64(i), MaxMs: float64(i)}
}

// show is like "ok×3 exit(a)→unhealthy×2".
func (l *checkLog) show() string {
	var b strings.Builder
	for _, c := range l.list {
		b.WriteString(c.Outcome)
		if c.Outcome != CheckOK {
			b.WriteString("(" + c.Output + ")")
		}
		if c.Status != "" {
			b.WriteString("→" + c.Status)
		}
		fmt.Fprintf(&b, "×%d ", c.Count)
	}
	return strings.TrimSpace(b.String())
}

func TestCheckFolding(t *testing.T) {
	ignored := check(1, CheckExit, "a", "")
	ignored.Ignored = true
	later := check(2, CheckOK, "", "")
	later.Run = time.Unix(2, 0)
	code := check(2, CheckExit, "a", "")
	code.ExitCode = 7
	for name, c := range map[string]struct {
		in   []Check
		want string
	}{
		"equal":           {[]Check{check(1, CheckOK, "", ""), check(2, CheckOK, "", ""), check(3, CheckOK, "", "")}, "ok×3"},
		"output of ok":    {[]Check{check(1, CheckOK, "a", ""), check(2, CheckOK, "b", "")}, "ok×2"},
		"output of exit":  {[]Check{check(1, CheckExit, "a", ""), check(2, CheckExit, "b", "")}, "exit(a)×1 exit(b)×1"},
		"only the time":   {[]Check{check(1, CheckExit, "12:00:01 failed after 3 ms", ""), check(2, CheckExit, "12:00:31 failed after 0.5s", "")}, "exit(12:00:31 failed after 0.5s)×2"},
		"another number":  {[]Check{check(1, CheckExit, "status 500", ""), check(2, CheckExit, "status 503", "")}, "exit(status 500)×1 exit(status 503)×1"},
		"outcome":         {[]Check{check(1, CheckExit, "a", ""), check(2, CheckTimeout, "a", "")}, "exit(a)×1 timeout(a)×1"},
		"exit code":       {[]Check{check(1, CheckExit, "a", ""), code}, "exit(a)×1 exit(a)×1"},
		"start period":    {[]Check{ignored, check(2, CheckExit, "a", "")}, "exit(a)×1 exit(a)×1"},
		"another run":     {[]Check{check(1, CheckOK, "", ""), later}, "ok×1 ok×1"},
		"not in a row":    {[]Check{check(1, CheckOK, "", ""), check(2, CheckExit, "a", ""), check(3, CheckOK, "", "")}, "ok×1 exit(a)×1 ok×1"},
		"change of state": {[]Check{check(1, CheckExit, "a", ""), check(2, CheckExit, "a", "unhealthy"), check(3, CheckExit, "a", "")}, "exit(a)×1 exit(a)→unhealthy×2"},
	} {
		var l checkLog
		for _, x := range c.in {
			l.add(x)
		}
		if got := l.show(); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	var l checkLog
	l.add(check(1, CheckOK, "a", ""))
	l.add(check(9, CheckOK, "b", ""))
	l.add(check(3, CheckOK, "b", ""))
	if c := l.list[0]; !c.Varied || c.Output != "b" || c.First.Unix() != 1 || c.Last.Unix() != 3 || c.Ms != 3 || c.MaxMs != 9 {
		t.Errorf("%+v", c)
	}
}

func TestCheckLimit(t *testing.T) {
	var l checkLog
	runs := 0
	add := func(c Check) { l.add(c); runs++ }
	count := func(outcome string) (n int) {
		for _, c := range l.list {
			if c.Outcome == outcome {
				n++
			}
		}
		return n
	}
	valid := func(when string) {
		kept := l.dropped
		for _, c := range l.list {
			kept += c.Count
		}
		if len(l.list) > maxChecks || kept != runs {
			t.Errorf("%s: %d entries, %d of %d runs", when, len(l.list), kept, runs)
		}
	}
	add(check(0, CheckOK, "", "healthy"))
	for i := range 40 {
		add(check(i, CheckExit, fmt.Sprint("e", i), ""))
		add(check(i, CheckOK, "", ""))
	}
	valid("mixed")
	if count(CheckExit) != 40 || l.list[0].Status != "healthy" || l.list[len(l.list)-1].Outcome != CheckOK {
		t.Errorf("failures were dropped before successes: %s", l.show())
	}
	for i := range 100 {
		add(check(i, CheckExit, fmt.Sprint("f", i), ""))
	}
	valid("failures")
	if count(CheckOK) != 1 || l.list[0].Status != "healthy" || l.list[len(l.list)-1].Output != "f99" || l.list[1].Output != "f41" {
		t.Errorf("the wrong failures were dropped: %s", l.show())
	}
	for i := range 100 {
		add(check(i, CheckExit, fmt.Sprint("g", i), "unhealthy"))
	}
	valid("changes")
	if l.list[0].Output != "g40" || l.list[len(l.list)-1].Output != "g99" {
		t.Errorf("the wrong changes were dropped: %s", l.show())
	}
	add(check(1, CheckOK, "", ""))
	if l.list[len(l.list)-1].Outcome != CheckOK {
		t.Error("the last check was dropped")
	}
	valid("last")
}

func TestCheckReason(t *testing.T) {
	failed := func(err string) probe {
		return probe{HealthResult: HealthResult{ExitCode: -1, Output: err}, outcome: CheckError}
	}
	exit := func(code int) probe { return probe{HealthResult: HealthResult{ExitCode: code}, outcome: CheckExit} }
	for _, c := range []struct {
		p    probe
		argv string
		want string
	}{
		{probe{outcome: CheckOK}, "/bin/true", ""},
		{probe{outcome: CheckTimeout}, "sleep 9", "timed out after 1.5s"},
		{failed("exec nosuch: ENOENT"), "nosuch", "command not found: nosuch"},
		{failed("exec /etc/passwd: EACCES"), "/etc/passwd", "not executable: /etc/passwd"},
		{failed("no such user"), "true", "could not be started"},
		{failed("no command specified"), "", "no command"},
		{exit(1), "/bin/sh -c x", "exit code 1"},
		{exit(127), "/bin/sh -c x", "command not found (exit code 127)"},
		{exit(126), "bash -c x", "command not executable (exit code 126)"},
		{exit(127), "/check", "exit code 127"},
	} {
		if got := c.p.reason(strings.Fields(c.argv), 1500*time.Millisecond); got != c.want {
			t.Errorf("%s: %s, want %s", c.argv, got, c.want)
		}
	}
}

func TestHealthInfo(t *testing.T) {
	c := &Ctr{Image: &image.Image{}, state: "running"}
	if c.HealthInfo() != nil {
		t.Error("a check without a configuration")
	}
	c.Config.Healthcheck = &image.HealthConfig{Test: []string{"CMD-SHELL", "curl -f localhost"}, Timeout: 2 * time.Second}
	if i := c.HealthInfo(); i.Status != healthNone || i.Interval != 30 || i.Timeout != 2 || i.Retries != 3 || !i.Shell || i.Checks == nil || c.HealthCommand() != "/bin/sh -c curl -f localhost" {
		t.Errorf("%+v", i)
	}
	c.health = &Health{Status: healthHealthy, FailingStreak: 1}
	c.checks.add(check(1, CheckOK, "", healthHealthy))
	bad := check(2, CheckExit, "x", "")
	bad.Reason = "exit code 1"
	c.checks.add(bad)
	if i := c.HealthInfo(); len(i.Checks) != 2 || i.Checks[0].Output != "x" || c.failingLocked() != "exit code 1" {
		t.Errorf("%+v", i)
	}
	if c.checks.list[0].Outcome != CheckOK {
		t.Error("the log itself was turned around")
	}
	if c.state = "exited"; c.failingLocked() != "" {
		t.Error("a container that ended is failing")
	}
}
