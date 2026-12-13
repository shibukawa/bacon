package httptap

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"strings"
	"time"
)

// A Talk is a request whose messages are worth to be seen one by one, with
// their times: one with JSON-RPC, or one that is answered with a stream of
// messages (text/event-stream, or JSON in lines) as programs for AI do it. It
// is passed on while it goes on, so it comes in pieces with the same ID.
type Talk struct {
	ID      uint64
	Start   *TalkStart `json:",omitempty"` // in the first piece
	Status  int        `json:",omitempty"` // once it is known, with Type
	Type    string     `json:",omitempty"` // media type of the answer
	Entries []Entry    `json:",omitempty"`
	End     string     `json:",omitempty"` // in the last piece: done, broken, or left if nobody followed it to the end
	At      float64    `json:",omitempty"` // of the end
}

type TalkStart struct {
	At     int64 // Unix ms
	Method string
	Path   string // without the query
	From   string // address of the client
	Trace  string // the traceparent header as it was sent
}

// Entry is a message. At is the time when its last byte was received or sent,
// in ms since the request.
type Entry struct {
	At    float64
	Out   bool   `json:",omitempty"` // from the container
	Event string `json:",omitempty"` // name of the event, or "comment"
	ID    string `json:",omitempty"` // of the event
	Data  string
	Cut   int `json:",omitempty"` // bytes of the data that are left out
}

// maxEntry is how much of a message is kept.
const maxEntry = 1 << 20

// KeepTalks makes the store look for talks for some seconds, like Keep does
// for files.
func (s *Store) KeepTalks() {
	s.start()
	s.talksUntil.Store(int64(time.Since(epoch) + keepTime))
}

func (s *Store) wantTalks() bool { return int64(time.Since(epoch)) < s.talksUntil.Load() }

func mediaType(h http.Header) string {
	t, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return t
}

func isJSON(typ string) bool {
	return typ == "application/json" || typ == "application/json-rpc" || typ == "application/jsonrequest" || strings.HasSuffix(typ, "+json")
}

func isStream(typ string) bool {
	switch typ {
	case "text/event-stream", "application/x-ndjson", "application/ndjson", "application/jsonl", "application/x-jsonlines", "application/json-lines":
		return true
	}
	return false
}

// sinceMs is exact to a microsecond.
func sinceMs(t, start time.Time) float64 { return math.Round(float64(t.Sub(start))/1e3) / 1e3 }

// limited takes at most maxEntry bytes of what is written to it.
type limited struct {
	b   []byte
	cut int
}

func (l *limited) Write(b []byte) (int, error) {
	n := min(len(b), maxEntry-len(l.b))
	l.b = append(l.b, b[:n]...)
	l.cut += len(b) - n
	return len(b), nil
}

func (l *limited) entry(at float64, out bool) Entry {
	return Entry{At: at, Out: out, Data: strings.ToValidUTF8(string(l.b), "�"), Cut: l.cut}
}

// unpack returns the body of a message without its encoding, or nil.
func unpack(h http.Header, body io.Reader) io.Reader {
	switch e := strings.ToLower(strings.TrimSpace(h.Get("Content-Encoding"))); e {
	case "", "identity":
		return body
	case "gzip", "x-gzip":
		if r, err := gzip.NewReader(body); err == nil {
			return r
		}
	}
	return nil
}

// ask reads the body of a request with JSON. A talk starts now if it is
// JSON-RPC, and else if the answer is a stream.
func (c *Conn) ask(x *exchange) error {
	if x.req.Method != "POST" || !isJSON(mediaType(x.req.Header)) {
		return nil
	}
	body := unpack(x.req.Header, x.req.Body)
	if body == nil {
		return nil
	}
	var l limited
	_, err := io.Copy(&l, body)
	e := l.entry(sinceMs(c.in.last(), x.at), false)
	x.asked = &e
	if b := bytes.TrimSpace(l.b); len(b) > 0 && (b[0] == '{' || b[0] == '[') && bytes.Contains(b, []byte(`"jsonrpc"`)) {
		c.begin(x)
	}
	return err
}

func (c *Conn) begin(x *exchange) {
	x.talk = c.s.id()
	t := Talk{ID: x.talk, Start: &TalkStart{
		At: x.at.UnixMilli(), Method: x.req.Method, Path: short(x.req.URL.Path), From: c.from.String(),
		Trace: short(strings.TrimSpace(x.req.Header.Get("Traceparent"))),
	}}
	if x.asked != nil {
		t.Entries = []Entry{*x.asked}
	}
	c.s.Talked(t)
}

// answer reads the body of a response if it belongs to a talk.
func (c *Conn) answer(x *exchange, res *http.Response) error {
	typ := mediaType(res.Header)
	if x.talk == 0 {
		if !isStream(typ) {
			return nil
		}
		c.begin(x)
	}
	c.s.Talked(Talk{ID: x.talk, Status: res.StatusCode, Type: short(typ)})
	now := func() float64 { return sinceMs(c.out.last(), x.at) }
	say := func(e Entry) {
		e.Out = true
		e.Event, e.ID = short(e.Event), short(e.ID)
		c.s.Talked(Talk{ID: x.talk, Entries: []Entry{e}})
	}
	var err error
	body := unpack(res.Header, res.Body)
	switch {
	case body == nil:
		_, err = io.Copy(io.Discard, res.Body)
	case typ == "text/event-stream":
		err = readEvents(bufio.NewReader(body), now, say)
	case isStream(typ):
		err = readLines(bufio.NewReader(body), now, say)
	default:
		var l limited
		_, err = io.Copy(&l, body)
		if len(l.b) > 0 {
			say(l.entry(now(), true))
		}
	}
	return err
}

// finish ends the talk of an exchange, if there is one.
func (c *Conn) finish(x *exchange, err error) {
	if x.talk == 0 {
		return
	}
	t := Talk{ID: x.talk, End: "done", At: sinceMs(c.out.last(), x.at)}
	if errors.Is(err, errGivenUp) {
		t.End = "left"
	} else if err != nil {
		t.End = "broken"
	}
	if t.At < 0 { // there was no answer
		t.At = sinceMs(time.Now(), x.at)
	}
	c.s.Talked(t)
}

// readLine returns a line without its end. What is over the limit is left out.
func readLine(r *bufio.Reader) (l limited, err error) {
	for {
		b, e := r.ReadSlice('\n')
		if e == nil {
			b = b[:len(b)-1]
		}
		l.Write(b)
		if e == bufio.ErrBufferFull {
			continue
		}
		if l.cut == 0 {
			l.b = bytes.TrimSuffix(l.b, []byte("\r"))
		}
		return l, e
	}
}

func end(err error) error {
	if err == io.EOF {
		return nil
	}
	return err
}

func readLines(r *bufio.Reader, now func() float64, say func(Entry)) error {
	for {
		l, err := readLine(r)
		if len(bytes.TrimSpace(l.b)) > 0 {
			say(l.entry(now(), true))
		}
		if err != nil {
			return end(err)
		}
	}
}

// readEvents reads server-sent events. Comments count as well, as servers send
// them to show that they are still there.
func readEvents(r *bufio.Reader, now func() float64, say func(Entry)) error {
	var data, comment limited
	var e Entry
	var some, said bool // there is data, or a comment
	for {
		l, err := readLine(r)
		if len(l.b) > 0 {
			name, value, _ := strings.Cut(strings.TrimPrefix(string(l.b), "\ufeff"), ":")
			value = strings.TrimPrefix(value, " ")
			to := &data
			switch name {
			case "":
				to, said = &comment, true
			case "data":
				some = true
			case "event":
				e.Event = value
				continue
			case "id":
				e.ID = value
				continue
			default:
				continue
			}
			if len(to.b) > 0 {
				to.Write([]byte("\n"))
			}
			to.Write([]byte(value))
			to.cut += l.cut
			if err == nil {
				continue
			}
		}
		if some || e.Event != "" {
			d := data.entry(now(), true)
			d.Event, d.ID = e.Event, e.ID
			say(d)
		} else if said {
			d := comment.entry(now(), true)
			d.Event = "comment"
			say(d)
		}
		data, comment, e, some, said = limited{}, limited{}, Entry{}, false, false
		if err != nil {
			return end(err)
		}
	}
}
