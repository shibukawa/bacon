package monitor

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/shibukawa/tct/internal/api"
	"github.com/shibukawa/tct/internal/httptap"
)

// Messages of JSON-RPC and of streams are kept while a page asks for that, with
// the time of each. Like files they stay as long as the log from that time.
const (
	talkBytes   = 64 << 20 // of all
	talkCount   = 2000
	oneTalk     = 16 << 20
	oneEntries  = 20000
	entryMemory = 120 // besides its data
)

// Talk is a request with its messages.
type Talk struct {
	ID        string
	At        int64 // Unix ms
	Method    string
	Path      string
	Status    int // 0: not known yet
	Type      string
	From, To  string // services; From is empty if it is not a container
	Log       string // ID of the container
	Trace     string `json:",omitempty"` // ID, if its spans are known
	Label     string // what it is about, or ""
	Failed    string // the error in an answer, or ""
	End       string // "" while it goes on, see httptap.Talk
	First, Ms float64
	Answers   int
	Bytes     int
	Dropped   int // messages over the limits

	from    string // address
	named   bool   // From was looked up
	entries []httptap.Entry
	held    int // bytes of them
}

type talkstore struct {
	wanted atomic.Int32 // pages that ask for them

	mu      sync.Mutex
	talks   []*Talk // oldest first
	byID    map[string]*Talk
	bytes   int
	version int64
}

func (s *talkstore) keep(c *api.Ctr) {
	if s.wanted.Load() > 0 {
		c.KeepTalks()
	}
}

func (s *talkstore) add(by origin, p httptap.Talk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := fileKey(by.ID, p.ID)
	t := s.byID[id]
	if t == nil {
		if p.Start == nil {
			return // it was deleted
		}
		t = &Talk{ID: id, At: p.Start.At, Method: p.Start.Method, Path: p.Start.Path, To: by.Name, Log: by.ID, Trace: traceIn(p.Start.Trace), from: p.Start.From}
		if s.byID == nil {
			s.byID = map[string]*Talk{}
		}
		s.byID[id] = t
		s.talks = append(s.talks, t)
	}
	s.version++
	if p.Status != 0 {
		t.Status, t.Type = p.Status, p.Type
	}
	for _, e := range p.Entries {
		t.Bytes += len(e.Data) + e.Cut
		t.Ms = max(t.Ms, e.At)
		if e.Out {
			if t.Answers++; t.Answers == 1 {
				t.First = e.At
			}
			if t.Failed == "" {
				t.Failed = failure(e.Data)
			}
		} else if t.Label == "" {
			t.Label = about(e.Data)
		}
		n := len(e.Data) + entryMemory
		if len(t.entries) >= oneEntries || t.held+n > oneTalk {
			t.Dropped++
			continue
		}
		t.entries = append(t.entries, e)
		t.held += n
		s.bytes += n
	}
	if p.End != "" {
		t.End, t.Ms = p.End, max(t.Ms, p.At)
	}
	for len(s.talks) > 1 && (s.bytes > talkBytes || len(s.talks) > talkCount) {
		s.drop(s.talks[0])
		s.talks[0] = nil
		s.talks = s.talks[1:]
	}
}

func (s *talkstore) drop(t *Talk) {
	s.bytes -= t.held
	delete(s.byID, t.ID)
}

// expire deletes what is no more in the log, see filestore.expire.
func (s *talkstore) expire(start func(container string) (int64, bool)) {
	s.mu.Lock()
	ids := map[string]bool{}
	for _, t := range s.talks {
		ids[t.Log] = true
	}
	s.mu.Unlock()
	from := map[string]int64{}
	for id := range ids {
		if at, ok := start(id); ok {
			from[id] = at
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.talks = slices.DeleteFunc(s.talks, func(t *Talk) bool {
		at, ok := from[t.Log]
		if !ids[t.Log] || ok && t.At >= at {
			return false
		}
		s.drop(t)
		s.version++
		return true
	})
}

// name looks up the senders, see filestore.name.
func (s *talkstore) name(atlas func() *atlas) {
	s.mu.Lock()
	some := len(s.talks) > 0 && !s.talks[len(s.talks)-1].named
	s.mu.Unlock()
	if !some {
		return
	}
	a := atlas()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range slices.Backward(s.talks) {
		if t.named {
			break
		}
		t.From, t.named = a.service(t.from), true
	}
}

func (s *talkstore) state() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

func (s *talkstore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.talks, s.byID, s.bytes = nil, nil, 0
	s.version++
}

// traceIn returns the trace ID of a traceparent header.
func traceIn(header string) string {
	if p := strings.Split(header, "-"); len(p) >= 4 && len(p[1]) == 32 {
		return p[1]
	}
	return ""
}

// rpc is a message of JSON-RPC. The tool of a call is from MCP.
type rpc struct {
	Method string
	Params json.RawMessage
	Error  json.RawMessage
	Result json.RawMessage
	Model  any // of requests to language models
}

// several returns the messages of a batch, or the only one.
func several(data string) (l []rpc) {
	var one rpc
	if json.Unmarshal([]byte(data), &l) != nil {
		l = nil
		if json.Unmarshal([]byte(data), &one) == nil {
			l = []rpc{one}
		}
	}
	return l
}

// about says what a request is for: the method of JSON-RPC, with the name of
// the tool, or a model.
func about(data string) string {
	l := several(data)
	var out []string
	for _, m := range l {
		s := m.Method
		if s == "" {
			s, _ = m.Model.(string)
		} else {
			var p struct{ Name any }
			if json.Unmarshal(m.Params, &p) == nil {
				if name, ok := p.Name.(string); ok {
					s += " " + name
				}
			}
		}
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) > 4 {
		out = append(out[:4], "…")
	}
	return clip(strings.Join(out, ", "), 200)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// failure returns the error in an answer, or "".
func failure(data string) string {
	if !strings.Contains(data, `rror"`) { // "error", or "isError" of MCP
		return ""
	}
	for _, m := range several(data) {
		if len(m.Error) > 0 && string(m.Error) != "null" {
			var e struct{ Message string }
			if json.Unmarshal(m.Error, &e) != nil || e.Message == "" {
				json.Unmarshal(m.Error, &e.Message)
			}
			return clip(first(e.Message, "error"), 300)
		}
		var r struct {
			IsError bool
			Content []struct{ Text string }
		}
		if json.Unmarshal(m.Result, &r) == nil && r.IsError {
			for _, c := range r.Content {
				if c.Text != "" {
					return clip(c.Text, 300)
				}
			}
			return "error"
		}
	}
	return ""
}

func (s *Server) listTalks(w http.ResponseWriter, r *http.Request) error {
	s.talks.name(s.atlas)
	q := strings.ToLower(r.URL.Query().Get("q"))
	s.talks.mu.Lock()
	out := struct {
		Talks        []Talk
		Found, Total int
	}{[]Talk{}, 0, len(s.talks.talks)}
	for _, t := range slices.Backward(s.talks.talks) {
		if !strings.Contains(strings.ToLower(strings.Join([]string{t.Label, t.Path, t.From, t.To}, "\n")), q) {
			continue
		}
		if out.Found++; len(out.Talks) < listedFiles {
			out.Talks = append(out.Talks, *t)
		}
	}
	s.talks.mu.Unlock()
	for i := range out.Talks {
		s.known(&out.Talks[i])
	}
	return reply(w, out)
}

// known removes the trace if there are no spans of it.
func (s *Server) known(t *Talk) {
	if t.Trace != "" && !s.traces.has(t.Trace) {
		t.Trace = ""
	}
}

// talk sends the messages from number ?from on.
func (s *Server) talk(w http.ResponseWriter, r *http.Request) error {
	s.talks.name(s.atlas)
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	s.talks.mu.Lock()
	t := s.talks.byID[r.PathValue("id")]
	if t == nil {
		s.talks.mu.Unlock()
		fail(w, 404, "these messages were deleted with the log from that time")
		return nil
	}
	out := struct {
		Talk
		Entries []httptap.Entry
	}{*t, []httptap.Entry{}}
	out.Entries = append(out.Entries, t.entries[min(max(from, 0), len(t.entries)):]...)
	s.talks.mu.Unlock()
	s.known(&out.Talk)
	return reply(w, out)
}

func (s *Server) clearTalks(w http.ResponseWriter, r *http.Request) error {
	s.talks.clear()
	return reply(w, map[string]any{})
}
