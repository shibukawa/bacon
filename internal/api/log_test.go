//go:build windows

package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// slowWriter takes a while for each write until it is opened.
type slowWriter struct {
	bytes.Buffer
	open chan struct{}
	wait time.Duration
}

func (w *slowWriter) Write(p []byte) (int, error) {
	select {
	case <-w.open:
	case <-time.After(w.wait):
	}
	return w.Buffer.Write(p)
}

// fill writes n lines from a goroutine, as a container does.
func fill(l *logBuffer, n int) (want []byte, done chan struct{}) {
	done = make(chan struct{})
	var lines [][]byte
	for i := range n {
		lines = append(lines, fmt.Appendf(nil, "%d %s\n", i, strings.Repeat("x", 1000)))
	}
	go func() {
		defer close(done)
		for _, p := range lines {
			l.write(1, p)
		}
		l.endRun()
	}()
	return bytes.Join(lines, nil), done
}

func waiting(done chan struct{}) bool {
	select {
	case <-done:
		return false
	case <-time.After(100 * time.Millisecond):
		return true
	}
}

func finished(t *testing.T, what string, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal(what + " did not end")
	}
}

func TestLogSlowFollower(t *testing.T) {
	for _, attached := range []bool{true, false} {
		l := newLogBuffer()
		l.limit = 100 << 10 // for logs -f; attach waits for attachWindow
		f := l.follow(0, attached)
		w := &slowWriter{open: make(chan struct{}), wait: time.Millisecond}
		time.AfterFunc(200*time.Millisecond, func() { close(w.open) })
		if attached {
			l.limit = 4 << 20
		}
		want, done := fill(l, 10000)
		if err := f.copy(context.Background(), w, nil); err != nil {
			t.Fatal(err)
		}
		finished(t, "writer", done)
		if !bytes.Equal(w.Bytes(), want) {
			t.Errorf("attached=%v: got %d bytes, want %d", attached, w.Len(), len(want))
		}
		if l.end-l.start > l.limit {
			t.Errorf("attached=%v: %d bytes kept", attached, l.end-l.start)
		}
	}
}

// A paused docker logs -f holds up the container once, and learns about what
// it missed.
func TestLogStalledFollower(t *testing.T) {
	l := newLogBuffer()
	l.limit, l.stall = 100<<10, 200*time.Millisecond
	f := l.follow(0, false)
	start := time.Now()
	want, done := fill(l, 1000)
	finished(t, "writer", done)
	if d := time.Since(start); d < l.stall || d > 5*time.Second {
		t.Errorf("the writer took %v", d)
	}
	var out, errs bytes.Buffer
	if err := f.copy(context.Background(), &out, &errs); err != nil {
		t.Fatal(err)
	}
	if errs.String() != skipNotice {
		t.Errorf("notice %q", errs.String())
	}
	if out.Len() == 0 || !bytes.HasSuffix(want, out.Bytes()) {
		t.Errorf("got %d bytes that are not the end of the output", out.Len())
	}
}

func TestLogStalledAttach(t *testing.T) {
	for name, free := range map[string]func(*logBuffer, *follower){
		"release": func(l *logBuffer, _ *follower) { l.release() },
		"close":   func(_ *logBuffer, f *follower) { f.close() },
	} {
		l := newLogBuffer()
		f := l.attach(false)
		want, done := fill(l, 3000)
		if !waiting(done) {
			t.Errorf("%s: the writer did not wait", name)
		}
		free(l, f)
		finished(t, name+": writer", done)
		if name == "release" { // what fits into the buffer is still delivered
			var out bytes.Buffer
			f.copy(context.Background(), &out, nil)
			if !bytes.Equal(out.Bytes(), want) {
				t.Errorf("got %d bytes, want %d", out.Len(), len(want))
			}
		}
	}
}

// A follower does not see the next run, and streams can be left out.
func TestLogEndRun(t *testing.T) {
	l := newLogBuffer()
	l.write(1, []byte("before\n"))
	f, all := l.attach(false), l.attach(true)
	l.write(1, []byte("one\n"))
	l.write(2, []byte("err\n"))
	l.endRun()
	l.write(1, []byte("two\n"))
	var out, errs bytes.Buffer
	f.copy(context.Background(), &out, &errs)
	if out.String() != "one\n" || errs.String() != "err\n" {
		t.Errorf("got %q, %q", out.String(), errs.String())
	}
	out.Reset()
	all.copy(context.Background(), &out, nil)
	if out.String() != "before\none\n" {
		t.Errorf("all: got %q", out.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.attach(false).copy(ctx, io.Discard, nil); err != context.Canceled {
		t.Errorf("canceled: %v", err)
	}
}

func TestTailLines(t *testing.T) {
	for _, c := range []struct {
		in   string // entries separated by |
		n    int
		want string
	}{
		{"", 3, ""},
		{"a\nb\nc\n", 0, ""},
		{"a\nb\nc\n", 2, "b\nc\n"},
		{"a\nb\nc\n", 3, "a\nb\nc\n"},
		{"a\nb\nc\n", 9, "a\nb\nc\n"},
		{"a\nb\nc", 2, "b\nc"},
		{"a\nb|b\nc\n|d\n", 3, "bb\nc\nd\n"},
		{"a\n|b\n", 1, "b\n"},
		{"a\n\n\n", 2, "\n\n"},
	} {
		var es []logEntry
		for _, p := range strings.Split(c.in, "|") {
			es = append(es, logEntry{stream: 1, data: []byte(p)})
		}
		var got []byte
		for _, e := range tailLines(es, c.n) {
			got = append(got, e.data...)
		}
		if string(got) != c.want {
			t.Errorf("%q, %d: got %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

func TestLogWatcher(t *testing.T) {
	l := newLogBuffer()
	l.limit = 10_000
	f := l.watch(-1)
	defer f.close()
	_, done := fill(l, 100) // far more than the buffer holds; nobody reads
	finished(t, "a container with a stalled monitor", done)
	e, ok, skipped, ended := f.read()
	if !ok || !skipped || ended || !strings.HasPrefix(string(e.data), "9") || e.at.IsZero() {
		t.Errorf("after the loss: %.10q at %v, ok %v, skipped %v, ended %v", e.data, e.at, ok, skipped, ended)
	}
	for ok {
		_, ok, _, ended = f.read()
	}
	if ended {
		t.Error("the end of a run ended the monitor's view")
	}
	l.begin()
	l.write(1, []byte("next run"))
	if e, ok, skipped, _ := f.read(); !ok || skipped || string(e.data) != "next run" {
		t.Errorf("next run: %q, ok %v, skipped %v", e.data, ok, skipped)
	}
}

func TestLogTimes(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 60, time.UTC)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	l := newLogBuffer()
	for i, e := range []logEntry{
		{stream: 1, data: []byte("a\nb\n")}, {stream: 1, data: []byte("c")}, {stream: 2, data: []byte("err\n")},
		{stream: 1, data: []byte("c\n")}, {stream: 1, data: []byte("d\n")},
	} {
		e.at = at(i)
		l.entries = append(l.entries, e)
		l.end += e.cost()
	}
	var none time.Time
	const stamp = "2026-01-02T03:04:0"
	for _, tc := range []struct {
		tail         int
		since, until time.Time
		stamps       bool
		out, errs    string
	}{
		{-1, none, none, false, "a\nb\ncc\nd\n", "err\n"},
		{0, none, none, false, "", ""},
		{-1, at(3), none, false, "c\nd\n", ""},
		{-1, at(1), at(2), false, "c", "err\n"},
		{1, none, at(0), false, "b\n", ""}, // the last line of that time
		{1, at(5), none, false, "", ""},
		{-1, none, none, true,
			stamp + "5.000000060Z a\n" + stamp + "5.000000060Z b\n" + stamp + "6.000000060Z cc\n" + stamp + "9.000000060Z d\n",
			stamp + "7.000000060Z err\n"},
		{1, none, none, true, stamp + "9.000000060Z d\n", ""},
	} {
		f := l.logs(tc.tail, tc.since, tc.until, tc.stamps)
		f.finish()
		var out, errs bytes.Buffer
		if err := f.copy(context.Background(), &out, &errs); err != nil {
			t.Fatal(err)
		}
		f.close()
		if out.String() != tc.out || errs.String() != tc.errs {
			t.Errorf("%+v:\n%q %q", tc, out.String(), errs.String())
		}
	}
}
