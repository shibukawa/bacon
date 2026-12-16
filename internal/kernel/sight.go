package kernel

import (
	"bytes"
	"net/netip"
	"strconv"
	"time"
)

// Sighting is an HTTP request that arrived and belongs to a trace of
// OpenTelemetry, or, if Trace is empty, one that has none: the monitor shows
// those as requests of one hop.
type Sighting struct {
	Trace, Parent string     // IDs of the trace and of the span that waits for the answer, in hex; empty without a trace
	At            int64      // Unix ns
	From          netip.Addr // another container, or the gateway for all others
	// Conn is Burst.Conn of the connection, if its data belongs to one request
	// at a time; 0 for HTTP/2 or if it is not known.
	Conn uint64 `json:",omitempty"`

	// What the request asks for, only to tell health checks. The path has no
	// query. Both are empty if one is not known or the path is long.
	Method, Path string `json:",omitempty"`
}

// Watch makes the kernel look for requests with a trace for the next d and
// tell Kernel.OnSighting about them. It also records what the container uses,
// for UsedIn.
func (k *Kernel) Watch(d time.Duration) {
	k.watchUntil.Store(int64(time.Since(watchEpoch) + d))
	l := &k.usageLog
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.on {
		l.on = true
		go k.logUsage()
	}
}

func (k *Kernel) watched() bool {
	u := k.watchUntil.Load()
	return u != 0 && int64(time.Since(watchEpoch)) < u
}

var watchEpoch = time.Now()

// sniffer reads the requests of an HTTP connection as far as that is needed to
// find their traceparent headers. The zero value is for a new connection.
//
// The connections of other protocols, and those that were not followed from
// the start, are looked at only where data that arrived starts like a request
// or a frame of HTTP/2.
type sniffer struct {
	state   sniffState
	line    []byte // the start of one that has not arrived completely
	left    uint64 // of the body or chunk
	chunked bool
	found   bool          // in this request
	ask     []byte        // the method and the path of this request
	method  int           // length of the method in ask
	h2      *http2Sniffer // has the rest of the connection if it is not nil
	// all reports requests without a trace as well (with an empty Trace),
	// at the end of their headers.
	all bool
}

type sniffState uint8

const (
	snRequest   sniffState = iota // at the request line
	snHeader                      // at a header
	snLongLine                    // in a header that does not matter
	snBody                        // left bytes, then a request
	snChunkSize                   // at the line with the size of a chunk
	snChunk                       // left bytes with the end of the line, then snChunkSize
	snLost                        // not HTTP, or unknown
)

const (
	// maxSniffLine limits what is kept of a line that arrives in pieces.
	maxSniffLine = 16 << 10
	// maxSightPath limits the path of a Sighting. Longer ones are left out, as
	// a part could look like the path of a health check.
	maxSightPath   = 128
	maxSightMethod = 20
)

// lose is called instead of feed while nobody is interested.
func (s *sniffer) lose() { *s = sniffer{state: snLost, all: s.all} }

// feed reads what arrived and calls found for each request with a trace,
// without the time and the sender.
func (s *sniffer) feed(b []byte, found func(Sighting)) {
	if s.state == snLost {
		if startsFrame(b) {
			*s = sniffer{h2: &http2Sniffer{all: s.all}, all: s.all}
		} else if startsRequest(b) {
			*s = sniffer{all: s.all}
		} else {
			return
		}
	}
	for len(b) > 0 {
		if s.h2 != nil {
			if !s.h2.feed(b, found) {
				s.lose()
			}
			return
		}
		switch s.state {
		case snBody, snChunk:
			n := min(s.left, uint64(len(b)))
			b = b[n:]
			if s.left -= n; s.left == 0 {
				if s.state == snChunk {
					s.state = snChunkSize
				} else {
					s.state = snRequest
				}
			}
			continue
		}
		i := bytes.IndexByte(b, '\n')
		if s.state == snLongLine {
			if i < 0 {
				return
			}
			s.state, b = snHeader, b[i+1:]
			continue
		}
		if i < 0 {
			if len(s.line)+len(b) <= maxSniffLine {
				s.line = append(s.line, b...)
			} else if s.state == snHeader {
				s.state, s.line = snLongLine, nil
			} else {
				s.lose()
			}
			if s.state == snRequest && !startsRequest(s.line) {
				s.lose()
			}
			return
		}
		line := b[:i]
		b = b[i+1:]
		if len(s.line) > 0 {
			line = append(s.line, line...)
			s.line = s.line[:0]
		}
		s.readLine(bytes.TrimSuffix(line, []byte{'\r'}), found)
		if s.state == snLost {
			return
		}
	}
}

func (s *sniffer) readLine(line []byte, found func(Sighting)) {
	switch s.state {
	case snRequest:
		if len(line) == 0 {
			return // allowed between requests
		}
		if string(line) == http2Preface {
			s.h2 = &http2Sniffer{left: len(http2Rest), all: s.all}
			return
		}
		if !startsRequest(line) || !bytes.HasSuffix(line, []byte(" HTTP/1.1")) && !bytes.HasSuffix(line, []byte(" HTTP/1.0")) {
			s.lose()
			return
		}
		s.state, s.left, s.chunked, s.found = snHeader, 0, false, false
		method, target, _ := bytes.Cut(line, []byte{' '})
		target, _, _ = bytes.Cut(target, []byte{' '})
		s.ask = append(s.ask[:0], method...)
		s.method = len(s.ask)
		s.ask = append(s.ask, pathOf(target)...)
	case snHeader:
		if len(line) > 0 {
			s.header(line, found)
			return
		}
		if s.all && !s.found {
			s.found = true
			x := Sighting{}
			if len(s.ask) > s.method {
				x.Method, x.Path = string(s.ask[:s.method]), string(s.ask[s.method:])
			}
			found(x)
		}
		if s.chunked {
			s.state = snChunkSize
		} else if s.left > 0 {
			s.state = snBody
		} else {
			s.state = snRequest
		}
	case snChunkSize:
		size, _, _ := bytes.Cut(line, []byte{';'})
		n, err := strconv.ParseUint(string(bytes.TrimSpace(size)), 16, 62)
		if err != nil {
			s.lose()
		} else if n == 0 {
			// What follows are trailers up to an empty line, like headers.
			s.state, s.left, s.chunked, s.found = snHeader, 0, false, true
		} else {
			s.state, s.left = snChunk, n+2
		}
	}
}

func (s *sniffer) header(line []byte, found func(Sighting)) {
	i := bytes.IndexByte(line, ':')
	if i < 0 {
		return
	}
	is := func(name string) bool { return i == len(name) && bytes.EqualFold(line[:i], []byte(name)) }
	value := bytes.TrimSpace(line[i+1:])
	switch {
	case is("traceparent"):
		if s.found {
			return
		}
		if trace, parent, ok := parseTraceparent(value); ok {
			s.found = true
			x := Sighting{Trace: trace, Parent: parent}
			if len(s.ask) > s.method {
				x.Method, x.Path = string(s.ask[:s.method]), string(s.ask[s.method:])
			}
			found(x)
		}
	case is("content-length"):
		n, err := strconv.ParseUint(string(value), 10, 62)
		if err != nil {
			s.lose()
			return
		}
		s.left = n
	case is("transfer-encoding"):
		s.chunked = len(value) >= 7 && bytes.EqualFold(value[len(value)-7:], []byte("chunked"))
	}
}

// startsRequest reports whether b may be the start of a request: a method.
func startsRequest(b []byte) bool {
	for i, c := range b[:min(len(b), maxSightMethod)] {
		if c == ' ' {
			return i >= 3
		}
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return len(b) > 0 && len(b) < maxSightMethod
}

// pathOf returns the path that a request is for, or nil if it has none or is
// too long.
func pathOf(target []byte) []byte {
	target, _, _ = bytes.Cut(target, []byte{'?'})
	if i := bytes.Index(target, []byte("://")); i > 0 && target[0] != '/' { // to a proxy
		target = target[i+3:]
		target = target[max(0, bytes.IndexByte(target, '/')):]
	}
	if len(target) == 0 || target[0] != '/' || len(target) > maxSightPath {
		return nil
	}
	return target
}

// parseTraceparent reads the header of W3C Trace Context. It returns false for
// requests whose spans are not recorded: they would never arrive.
func parseTraceparent(v []byte) (trace, parent string, ok bool) {
	const size = len("00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	if len(v) < size || v[2] != '-' || v[35] != '-' || v[52] != '-' {
		return "", "", false
	}
	version, t, p, flags := v[:2], v[3:35], v[36:52], v[53:55]
	for _, part := range [][]byte{version, t, p, flags} {
		for _, c := range part {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return "", "", false
			}
		}
	}
	if string(version) == "ff" || string(version) == "00" && len(v) != size || len(v) > size && v[size] != '-' {
		return "", "", false
	}
	zero := func(b []byte) bool { return len(bytes.Trim(b, "0")) == 0 }
	if zero(t) || zero(p) {
		return "", "", false
	}
	f, _ := strconv.ParseUint(string(flags), 16, 8)
	return string(t), string(p), f&1 != 0
}
