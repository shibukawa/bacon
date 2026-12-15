package httptap

import (
	"bufio"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// Conn follows a connection that the container accepted, from the start of a
// request on.
type Conn struct {
	s        *Store
	from     netip.Addr
	in, out  *queue
	requests chan *exchange
}

// exchange is a request and its response.
type exchange struct {
	req    *http.Request
	at     time.Time
	files  []*File
	fields []Field
	body   *peek
	done   chan struct{} // the request was read to its end
}

// maxWaiting is how many requests a client may send before the first answer.
const maxWaiting = 100

// Follow returns a Conn from the address, or nil if files are not wanted now.
func (s *Store) Follow(from netip.Addr) *Conn {
	if !s.wanted() || s.held.Load() > maxHeld/2 {
		return nil
	}
	c := &Conn{s: s, from: from, in: newQueue(&s.held), out: newQueue(&s.held), requests: make(chan *exchange, maxWaiting)}
	go c.readRequests()
	go c.readResponses()
	return c
}

// Received and Sent get the data as the container sees it, and must be called
// before the peer can see the data. They return false if the connection is not
// followed any more. They do not block.
func (c *Conn) Received(b []byte) bool { return c.add(c.in, b) }
func (c *Conn) Sent(b []byte) bool     { return c.add(c.out, b) }

func (c *Conn) add(q *queue, b []byte) bool {
	if !c.s.wanted() {
		c.giveUp()
	}
	if q.add(b) {
		return true
	}
	c.giveUp()
	return false
}

// EndReceived and EndSent say that no more data comes.
func (c *Conn) EndReceived() { c.in.end(io.EOF) }
func (c *Conn) EndSent()     { c.out.end(io.EOF) }

func (c *Conn) giveUp() {
	c.in.end(errGivenUp)
	c.out.end(errGivenUp)
}

func (c *Conn) readRequests() {
	defer close(c.requests)
	r := bufio.NewReaderSize(c.in, 16<<10)
	for {
		req, err := http.ReadRequest(r)
		if err != nil {
			if err != io.EOF {
				c.giveUp()
			}
			return
		}
		x := &exchange{req: req, at: c.in.last(), body: &peek{r: req.Body}, done: make(chan struct{})}
		req.Body = x.body
		select {
		case c.requests <- x:
		default:
			close(x.done)
			c.giveUp()
			return
		}
		x.files, x.fields = uploads(req, &c.s.held, c.s.contents.Load())
		_, err = io.Copy(io.Discard, req.Body)
		close(x.done)
		if err != nil || req.Method == "CONNECT" {
			c.giveUp()
			return
		}
	}
}

func (c *Conn) readResponses() {
	r := bufio.NewReaderSize(c.out, 16<<10)
	for x := range c.requests {
		res, err := http.ReadResponse(r, x.req)
		for err == nil && res.StatusCode/100 == 1 && res.StatusCode != http.StatusSwitchingProtocols {
			res, err = http.ReadResponse(r, x.req)
		}
		var down *File
		var answer http.Header
		body := &peek{}
		status := 0
		if err == nil {
			status, answer = res.StatusCode, res.Header
			body.r = res.Body
			res.Body = body
			if c.s.contents.Load() {
				down = download(x.req, res, &c.s.held)
			}
			_, err = io.Copy(io.Discard, res.Body)
		}
		if err != nil || status == http.StatusSwitchingProtocols {
			// What follows is not HTTP. A request that is being read ends now.
			c.giveUp()
		}
		<-x.done
		e := &File{Kind: KindRequest, Header: headers(x.req.Header), Fields: x.fields,
			Body: x.body.text(x.req.Header.Get("Content-Encoding")), BodySize: x.body.size,
			Ms: float64(time.Since(x.at).Microseconds()) / 1000}
		if x.req.Host != "" {
			e.Header["Host"] = []string{cut(x.req.Host, maxValue)}
		}
		if answer != nil {
			e.AnswerHeader = headers(answer)
			e.AnswerBody, e.AnswerSize = body.text(answer.Get("Content-Encoding")), body.size
		}
		id := c.keep(e, x, status)
		for _, f := range x.files {
			f.Exchange = id
			c.keep(f, x, status)
		}
		if down != nil {
			down.Exchange = id
			c.keep(down, x, status)
		}
	}
}

// keep passes on a file and returns its ID, 0 if files are not wanted now.
func (c *Conn) keep(f *File, x *exchange, status int) uint64 {
	f.At = x.at.UnixMilli()
	f.Method, f.Status = x.req.Method, status
	f.Path = short(x.req.URL.Path)
	if f.Kind == KindRequest {
		f.Query = cut(x.req.URL.RawQuery, maxValue)
	}
	f.From = c.from.String()
	f.Trace = short(strings.TrimSpace(x.req.Header.Get("Traceparent")))
	return c.s.add(f)
}
