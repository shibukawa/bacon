package httptap

import (
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

// talks collects the pieces by ID.
type talks struct {
	mu    sync.Mutex
	order []uint64
	by    map[uint64]*Talk
	ended chan uint64
}

func (l *talks) add(p Talk) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.by[p.ID]
	if t == nil {
		t = &Talk{ID: p.ID, Start: p.Start}
		l.by[p.ID] = t
		l.order = append(l.order, p.ID)
	}
	if p.Status != 0 {
		t.Status, t.Type = p.Status, p.Type
	}
	t.Entries = append(t.Entries, p.Entries...)
	if p.End != "" {
		t.End, t.At = p.End, p.At
		l.ended <- p.ID
	}
}

func (l *talks) next(t *testing.T) *Talk {
	t.Helper()
	select {
	case id := <-l.ended:
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.by[id]
	case <-time.After(10 * time.Second):
		t.Fatal("no talk ended")
		return nil
	}
}

func serveTalks(t *testing.T, h http.HandlerFunc) (*tapped, *talks) {
	x := serve(t, h)
	x.s.until.Store(0) // no files
	l := &talks{by: map[uint64]*Talk{}, ended: make(chan uint64, 100)}
	x.s.Talked = l.add
	x.s.KeepTalks()
	return x, l
}

func TestTalks(t *testing.T) {
	const step = 60 * time.Millisecond
	release := make(chan struct{})
	x, l := serveTalks(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h := w.Header()
		switch r.URL.Path {
		case "/rpc":
			h.Set("Content-Type", "application/json; charset=utf-8")
			<-release
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%d}`, len(b))
		case "/notify":
			w.WriteHeader(202)
		case "/mcp", "/mcpz":
			h.Set("Content-Type", "text/event-stream")
			to, flush := io.Writer(w), func() {}
			if r.URL.Path == "/mcpz" {
				h.Set("Content-Encoding", "gzip")
				z := gzip.NewWriter(w)
				defer z.Close()
				to, flush = z, func() { z.Flush() }
			}
			for _, s := range []string{": ping\n\n", "event: message\nid: 7\ndata: {\"a\":\ndata: 1}\n\n", "data: last\r\n\r\nretry: 5\n\ndata:x"} {
				io.WriteString(to, s)
				flush()
				w.(http.Flusher).Flush()
				time.Sleep(step)
			}
		case "/lines":
			h.Set("Content-Type", "application/x-ndjson")
			io.WriteString(w, "{\"n\":1}\n")
			w.(http.Flusher).Flush()
			time.Sleep(step)
			io.WriteString(w, "{\"n\":2}\r\n\n{\"n\":3}")
		case "/plain":
			h.Set("Content-Type", "application/json")
			io.WriteString(w, "{}")
		case "/cut":
			h.Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: 1\n\ndata: half")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
	})
	post := func(path, body string) {
		q, _ := http.NewRequest("POST", x.URL+path, strings.NewReader(body))
		q.Header.Set("Content-Type", "application/json")
		q.Header.Set("traceparent", "tp")
		q.Header.Set("Accept-Encoding", "gzip")
		res, err := http.DefaultTransport.RoundTrip(q)
		if err != nil {
			t.Error(err)
			return
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}

	// A request is there before its answer.
	const ask = `{"jsonrpc":"2.0","id":1,"method":"sum"}`
	go post("/rpc?key=1", ask)
	for i := 0; ; i++ {
		l.mu.Lock()
		n := len(l.order)
		l.mu.Unlock()
		if n == 1 {
			break
		}
		if i > 1000 {
			t.Fatal("the request was not seen")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(step)
	close(release)
	got := l.next(t)
	if s := got.Start; s.Path != "/rpc" || s.Method != "POST" || s.Trace != "tp" || s.From != "10.0.0.9" || got.Status != 200 || got.Type != "application/json" || got.End != "done" {
		t.Errorf("%+v %+v", got, s)
	}
	if e := got.Entries; len(e) != 2 || e[0].Data != ask || e[0].Out || !e[1].Out || e[1].Data != `{"jsonrpc":"2.0","id":1,"result":39}` || e[1].At-e[0].At < float64(step.Milliseconds()) {
		t.Errorf("%+v", e)
	}

	post("/notify", `[{"jsonrpc":"2.0","method":"x"}]`)
	if got := l.next(t); len(got.Entries) != 1 || got.Status != 202 || got.End != "done" {
		t.Errorf("%+v", got)
	}

	for _, path := range []string{"/mcp", "/mcpz"} {
		post(path, `{"model":"m"}`)
		got = l.next(t)
		e := got.Entries
		if len(e) != 5 || e[0].Data != `{"model":"m"}` || e[1].Event != "comment" || e[1].Data != "ping" || e[2].Event != "message" || e[2].ID != "7" || e[2].Data != "{\"a\":\n1}" || e[3].Data != "last" || e[4].Data != "x" {
			t.Fatalf("%s: %+v", path, e)
		}
		for i := 2; i < 4; i++ {
			if d := e[i].At - e[i-1].At; d < 50 || d > 1000 {
				t.Errorf("%s: %v ms between messages %d and %d", path, d, i-1, i)
			}
		}
	}

	post("/lines", `{}`)
	if e := l.next(t).Entries; len(e) != 4 || e[1].Data != `{"n":1}` || e[2].Data != `{"n":2}` || e[3].Data != `{"n":3}` || e[2].At-e[1].At < 50 {
		t.Errorf("%+v", e)
	}
	post("/plain", `{}`) // neither of both
	post("/cut", `{}`)
	if got := l.next(t); got.Start.Path != "/cut" || got.End != "broken" || len(got.Entries) < 2 || got.Entries[1].Data != "1" {
		t.Errorf("%+v", got)
	}
	if n := x.s.held.Load(); n != 0 {
		t.Errorf("%d bytes are held", n)
	}
}

func TestReadEvents(t *testing.T) {
	long := strings.Repeat("y", maxEntry+10)
	for text, want := range map[string]string{
		"data: a\n\ndata:b\n\n":                "a|b|",
		"\ufeffdata: a\n\n\n\n":                "a|",
		"data\n\n":                             "|",
		"event: ping\n\n":                      "ping=|",
		"foo: 1\n\n: c\n: d\n\n":               "comment=c\nd|",
		"data: a\n: c\ndata: b\r\n\r\n":        "a\nb|",
		"data: " + long + "\n\ndata: next\n\n": "cut 16|next|",
	} {
		for _, r := range []io.Reader{strings.NewReader(text), iotest.OneByteReader(strings.NewReader(text))} {
			got := ""
			err := readEvents(bufio.NewReader(r), func() float64 { return 0 }, func(e Entry) {
				if e.Event != "" {
					got += e.Event + "="
				}
				if e.Cut > 0 {
					got += fmt.Sprintf("cut %d|", e.Cut)
				} else {
					got += e.Data + "|"
				}
			})
			if got != want || err != nil {
				t.Errorf("%.40q: %.80q, %v", text, got, err)
			}
		}
	}
	fail := errors.New("x")
	if err := readEvents(bufio.NewReader(iotest.ErrReader(fail)), func() float64 { return 0 }, func(Entry) {}); err != fail {
		t.Error(err)
	}
}
