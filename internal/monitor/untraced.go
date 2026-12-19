package monitor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
)

// Programs without OpenTelemetry send no spans, but the kernels see the HTTP
// requests that arrive in containers (a Sighting with an empty Trace). Each
// becomes a trace of its own with one server span: a hop on the map from the
// container that sent it, or from outside, to the one that got it. What the
// request caused further is not known, so the hops of one request stand
// alone. The span ends with the answer on the same connection, as the bursts
// of the kernel tell; HTTP/2 shares its connections, so its requests have no
// end.

const (
	// untracedAttr marks the spans that bacon made up.
	untracedAttr = "bacon.untraced"
	// answerWait is how long a request waits for its answer. Then it is
	// shown without one.
	answerWait = 5 * time.Second
	maxPending = 2000
	// maxUntraced limits the requests per second that become traces, so that
	// a busy program does not push the traces of others out.
	maxUntraced = 100
)

type pendingReq struct {
	by   origin
	x    kernel.Sighting
	came time.Time
}

// untraced turns requests without a trace into traces.
type untraced struct {
	mu      sync.Mutex
	pending []pendingReq // the oldest first
	second  int64        // Unix s of count
	count   int
	dropped int // over maxUntraced

	flows *flows
	add   func(origin, otlp.Batch) // traces.add
	now   func() time.Time         // for tests
}

// saw takes the requests without a trace of l.
func (u *untraced) saw(by origin, l []kernel.Sighting) {
	u.mu.Lock()
	for _, x := range l {
		if x.Trace == "" {
			u.pending = append(u.pending, pendingReq{by, x, u.now()})
		}
	}
	if n := len(u.pending) - maxPending; n > 0 {
		u.pending = append([]pendingReq(nil), u.pending[n:]...)
	}
	u.mu.Unlock()
	u.check()
}

// check makes traces of the requests whose answers went out, and of those
// that waited too long.
func (u *untraced) check() {
	type made struct {
		by       origin
		span     otlp.Span
		conn     uint64
		answered bool
	}
	var done []made
	u.mu.Lock()
	now := u.now()
	kept := u.pending[:0]
	for _, p := range u.pending {
		end, answered := u.flows.answer(p.by, p.x.Conn, p.x.At)
		// HTTP/2 shares its connections: the answer cannot be told.
		if !answered && p.x.Conn != 0 && now.Sub(p.came) <= answerWait {
			kept = append(kept, p)
			continue
		}
		if s := now.Unix(); s != u.second {
			u.second, u.count = s, 0
		}
		if u.count >= maxUntraced {
			u.dropped++
			continue
		}
		u.count++
		if !answered {
			end = p.x.At
		}
		done = append(done, made{p.by, untracedSpan(p.x, end), p.x.Conn, answered})
	}
	clear(u.pending[len(kept):])
	u.pending = kept
	u.mu.Unlock()
	for _, m := range done {
		if m.answered {
			// So that the map shows what went through the connection.
			// The span has no parent: its own ID stands for it.
			u.flows.arrive(m.by, []kernel.Sighting{{Trace: m.span.Trace, Parent: m.span.ID, At: m.span.Start, Conn: m.conn}})
		}
		u.add(m.by, otlp.Batch{Spans: []otlp.Span{m.span}})
	}
}

// run checks for requests that waited too long.
func (u *untraced) run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			u.check()
		case <-ctx.Done():
			return
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// untracedSpan is the span of a request without a trace.
func untracedSpan(x kernel.Sighting, end int64) otlp.Span {
	name := "HTTP request"
	attrs := []otlp.Attr{{K: untracedAttr, V: "true"}}
	if x.Method != "" {
		name = x.Method + " " + x.Path
		attrs = append(attrs, otlp.Attr{K: "http.request.method", V: x.Method}, otlp.Attr{K: "url.path", V: x.Path})
	}
	if x.From.IsValid() {
		attrs = append(attrs, otlp.Attr{K: "client.address", V: x.From.String()})
	}
	return otlp.Span{Trace: randomHex(16), ID: randomHex(8), Name: name, Kind: "server", Start: x.At, End: max(end, x.At), Attrs: attrs}
}
