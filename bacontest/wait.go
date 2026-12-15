package bacontest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Wait tells when a template's program is ready, so that [Template.Setup]
// can run and the template can be forked.
type Wait interface {
	wait(ctx context.Context, c *Container) error
}

// ForLog waits until the container's output has a line that matches the
// regular expression pattern, n times (at least once). PostgreSQL, for
// example, says "database system is ready to accept connections" twice:
// after initdb and when it is really ready.
func ForLog(pattern string, n int) Wait {
	return logWait{regexp.MustCompile(pattern), max(n, 1)}
}

type logWait struct {
	re *regexp.Regexp
	n  int
}

func (l logWait) wait(ctx context.Context, c *Container) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := &lineMatcher{re: l.re, n: l.n, done: cancel}
	err := c.followLogs(ctx, m)
	if m.matched() {
		return nil
	}
	if err == nil || errors.Is(err, context.Canceled) {
		err = errors.New("the container stopped")
	}
	return fmt.Errorf("waiting for %q in the output: %w", l.re, err)
}

// lineMatcher counts lines that match re.
type lineMatcher struct {
	mu   sync.Mutex
	re   *regexp.Regexp
	n    int
	seen int
	part string
	done func()
}

func (m *lineMatcher) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.part += string(p)
	for {
		line, rest, ok := strings.Cut(m.part, "\n")
		if !ok {
			break
		}
		m.part = rest
		if m.re.MatchString(line) {
			m.seen++
		}
	}
	if m.seen >= m.n {
		m.done()
	}
	return len(p), nil
}

func (m *lineMatcher) matched() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen >= m.n
}

// ForExec waits until the command, run in the container every 100 ms, ends
// with exit code 0, such as pg_isready or redis-cli ping.
func ForExec(cmd ...string) Wait { return execWait(cmd) }

type execWait []string

func (e execWait) wait(ctx context.Context, c *Container) error {
	var last string
	for {
		r, err := c.Exec(ctx, e...)
		if err == nil && r.ExitCode == 0 {
			return nil
		}
		if err != nil {
			last = err.Error()
		} else {
			last = fmt.Sprintf("exit code %d: %s", r.ExitCode, strings.TrimSpace(r.Stdout+r.Stderr))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %q to succeed (last: %s): %w", []string(e), last, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ForAll waits for each of the waits in turn.
func ForAll(waits ...Wait) Wait { return allWait(waits) }

type allWait []Wait

func (a allWait) wait(ctx context.Context, c *Container) error {
	for _, w := range a {
		if err := w.wait(ctx, c); err != nil {
			return err
		}
	}
	return nil
}
