//go:build windows

package api

import (
	"bytes"
	"context"
	"io"
	"sync"
	"time"
)

const (
	logLimit     = 32 << 20 // kept per container
	entryCost    = 64       // memory of an entry besides its data
	attachWindow = 1 << 20  // an attached client may be this much behind
	stallTimeout = 3 * time.Second
)

// skipNotice tells a client of docker logs -f that it lost output.
const skipNotice = "\ntct: some output was skipped because this client read too slowly\n"

type logEntry struct {
	stream int // 1 stdout, 2 stderr
	data   []byte
	at     time.Time // when it was written
}

func (e logEntry) cost() int64 { return int64(len(e.data)) + entryCost }

// logBuffer keeps the recent output of a container. Followers read it at
// their own pace, each from its own position, and slow down the container
// rather than lose output:
//
//   - The container waits for an attached client without a limit, like in
//     Docker. Such a client is a terminal or pipe that may be paused.
//   - It waits for docker logs -f only when it would overwrite what the client
//     has not read, and only while the client makes progress.
//   - It never waits for the monitor (see watch), which skips what it misses.
//
// Nothing waits once the container is killed or its main process ended.
type logBuffer struct {
	limit int64
	stall time.Duration

	mu        sync.Mutex
	entries   []logEntry
	first     int64 // number of entries[0], counted from the first output
	start     int64 // cost of everything before entries[0]
	end       int64 // cost of everything
	followers map[*follower]struct{}
	released  bool
	moved     chan struct{} // wakes the writer; there is only one at a time
}

func newLogBuffer() *logBuffer {
	return &logBuffer{limit: logLimit, stall: stallTimeout, followers: map[*follower]struct{}{}, moved: make(chan struct{}, 1)}
}

// follower is one client's position in a logBuffer.
type follower struct {
	l        *logBuffer
	attached bool
	watching bool          // see watch
	stamps   bool          // start each line with its time
	since    time.Time     // skip what is older, unless zero
	until    time.Time     // skip what is newer, unless zero
	wake     chan struct{} // there may be more to read

	// Protected by l.mu.
	past     []logEntry // to be read before the buffer
	next     int64      // number of the next entry to read
	consumed int64      // cost of what the client has taken
	pending  int64      // cost of the entry it is being sent
	progress time.Time  // when it last took something, or fell behind
	last     int64      // number of the entry to end before; -1 means not known yet
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (l *logBuffer) write(stream int, p []byte) {
	e := logEntry{stream: stream, data: append([]byte(nil), p...), at: time.Now()}
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		wait, limit := l.blocked(e.cost())
		if !wait {
			break
		}
		l.mu.Unlock()
		var timeout <-chan time.Time
		var t *time.Timer
		if limit > 0 {
			t = time.NewTimer(limit)
			timeout = t.C
		}
		select {
		case <-l.moved:
		case <-timeout:
		}
		if t != nil {
			t.Stop()
		}
		l.mu.Lock()
	}
	now := time.Now()
	for f := range l.followers {
		if f.consumed == l.end {
			f.progress = now
		}
		notify(f.wake)
	}
	l.entries = append(l.entries, e)
	l.end += e.cost()
	for l.end-l.start > l.limit && len(l.entries) > 1 {
		l.start += l.entries[0].cost()
		l.first++
		l.entries[0] = logEntry{} // the array lives on
		l.entries = l.entries[1:]
	}
}

// blocked reports whether a write has to wait for a follower, and for how
// long at most; 0 means without a limit.
func (l *logBuffer) blocked(cost int64) (bool, time.Duration) {
	if l.released {
		return false, 0
	}
	var limit time.Duration
	for f := range l.followers {
		if f.last >= 0 || f.watching {
			continue
		}
		behind := l.end - f.consumed
		if f.attached {
			if behind > attachWindow {
				return true, 0
			}
		} else if behind > 0 && behind+cost > l.limit {
			if left := l.stall - time.Since(f.progress); left > limit {
				limit = left
			}
		}
	}
	return limit > 0, limit
}

// begin makes writes wait for followers again, for a new run.
func (l *logBuffer) begin() {
	l.mu.Lock()
	l.released = false
	l.mu.Unlock()
}

// release lets all writes proceed. Little can follow: the main process is
// gone or about to be.
func (l *logBuffer) release() {
	l.mu.Lock()
	l.released = true
	l.mu.Unlock()
	notify(l.moved)
}

// endRun ends the followers after what is written so far.
func (l *logBuffer) endRun() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for f := range l.followers {
		if !f.watching {
			f.finishLocked()
		}
	}
}

// attach follows the output from now on, or with all from the start of the
// buffer.
func (l *logBuffer) attach(all bool) *follower {
	tail := 0
	if all {
		tail = -1
	}
	return l.follow(tail, true)
}

// follow returns a follower that first reads the last lines of the buffer;
// -1 means all.
func (l *logBuffer) follow(tail int, attached bool) *follower {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.followLocked(tail, attached)
}

// logs returns a follower for docker logs. The last lines are counted among
// those of the wanted time. Output belongs to the time when it was written,
// also if it does not start at the beginning of a line.
func (l *logBuffer) logs(tail int, since, until time.Time, stamps bool) *follower {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.followLocked(min(tail, 0), false)
	f.since, f.until, f.stamps = since, until, stamps
	if tail > 0 {
		es := l.entries
		if !since.IsZero() || !until.IsZero() {
			es = nil
			for _, e := range l.entries {
				if f.wants(e.at) {
					es = append(es, e)
				}
			}
		}
		f.past = tailLines(es, tail)
	}
	return f
}

func (f *follower) wants(at time.Time) bool {
	return (f.since.IsZero() || !at.Before(f.since)) && (f.until.IsZero() || !at.After(f.until))
}

func (l *logBuffer) followLocked(tail int, attached bool) *follower {
	f := &follower{
		l: l, attached: attached, wake: make(chan struct{}, 1), last: -1,
		next: l.first + int64(len(l.entries)), consumed: l.end, progress: time.Now(),
	}
	if tail < 0 {
		f.next, f.consumed = l.first, l.start
	} else {
		f.past = tailLines(l.entries, tail)
	}
	l.followers[f] = struct{}{}
	return f
}

// watch returns a follower that the container never waits for. It goes on when
// the container ends and starts again.
func (l *logBuffer) watch(tail int) *follower {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.followLocked(tail, false)
	f.watching = true
	return f
}

func (f *follower) close() {
	f.l.mu.Lock()
	delete(f.l.followers, f)
	f.l.mu.Unlock()
	notify(f.l.moved)
}

// finish ends the follower after what is written so far.
func (f *follower) finish() {
	f.l.mu.Lock()
	f.finishLocked()
	f.l.mu.Unlock()
}

func (f *follower) finishLocked() {
	if f.last < 0 {
		f.last = f.l.first + int64(len(f.l.entries))
		notify(f.wake)
		notify(f.l.moved)
	}
}

// read returns the next entry, if there is one, and whether output was lost
// before it. Calling it means that the client has taken the previous entry.
func (f *follower) read() (e logEntry, ok, skipped, ended bool) {
	l := f.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if f.pending > 0 {
		f.consumed += f.pending
		f.pending = 0
		f.progress = time.Now()
		notify(l.moved)
	}
	if len(f.past) > 0 {
		e, f.past = f.past[0], f.past[1:]
		f.progress = time.Now()
		return e, true, false, false
	}
	if f.next < l.first {
		f.next, f.consumed, skipped = l.first, l.start, true
	}
	if f.last >= 0 && f.next >= f.last {
		return e, false, skipped, true
	}
	i := f.next - l.first
	if i == int64(len(l.entries)) {
		return e, false, skipped, false
	}
	e = l.entries[i]
	f.next++
	f.pending = e.cost()
	return e, true, skipped, false
}

// copy writes the output until the follower ends, a write fails or ctx is
// done. A nil writer discards its stream.
func (f *follower) copy(ctx context.Context, stdout, stderr io.Writer) error {
	var midLine [3]bool // by stream
	for {
		e, ok, skipped, ended := f.read()
		if skipped {
			w := stderr
			if w == nil {
				w = stdout
			}
			midLine = [3]bool{}
			if w != nil {
				if _, err := io.WriteString(w, skipNotice); err != nil {
					return err
				}
			}
		}
		switch {
		case ok:
			w := stdout
			if e.stream == 2 {
				w = stderr
			}
			if w != nil && len(e.data) > 0 && f.wants(e.at) {
				data := e.data
				if f.stamps {
					data = stamp(data, e.at, midLine[e.stream])
					midLine[e.stream] = data[len(data)-1] != '\n'
				}
				if _, err := w.Write(data); err != nil {
					return err
				}
			}
		case ended:
			return nil
		default:
			select {
			case <-f.wake:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// stamp puts the time before each line that starts in p, in Docker's format.
func stamp(p []byte, at time.Time, midLine bool) []byte {
	prefix := at.UTC().Format("2006-01-02T15:04:05.000000000Z07:00 ")
	var out []byte
	for line := range bytes.Lines(p) {
		if !midLine {
			out = append(out, prefix...)
		}
		out = append(out, line...)
		midLine = false
	}
	return out
}

// tailLines returns a copy of the last n lines. An entry can hold many lines
// or a part of one.
func tailLines(es []logEntry, n int) []logEntry {
	if n <= 0 || len(es) == 0 {
		return nil
	}
	if bytes.HasSuffix(es[len(es)-1].data, []byte("\n")) {
		n++ // it ends the last line and does not start another one
	}
	for i := len(es) - 1; i >= 0; i-- {
		d := es[i].data
		for j := len(d); ; {
			if j = bytes.LastIndexByte(d[:j], '\n'); j < 0 {
				break
			}
			if n--; n == 0 {
				out := append([]logEntry(nil), es[i:]...)
				out[0].data = d[j+1:]
				return out
			}
		}
	}
	return append([]logEntry(nil), es...)
}

type streamWriter struct {
	l      *logBuffer
	stream int
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.l.write(w.stream, p)
	return len(p), nil
}
