package kernel

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const aTrace, aSpan = "0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331"

func sniff(s *sniffer, pieces ...string) (out []string) {
	for _, p := range pieces {
		s.feed([]byte(p), func(x Sighting) { out = append(out, x.Trace+"/"+x.Parent) })
	}
	return out
}

// sniffAsks is sniff with what the requests ask for.
func sniffAsks(s *sniffer, pieces ...string) (out []string) {
	for _, p := range pieces {
		s.feed([]byte(p), func(x Sighting) { out = append(out, asked(x.Trace+"/"+x.Parent, x.Method, x.Path)) })
	}
	return out
}

func asked(id, method, path string) string { return id + " " + method + " " + path }

func TestTraceparent(t *testing.T) {
	for v, want := range map[string]bool{
		"00-" + aTrace + "-" + aSpan + "-01":                   true,
		"00-" + aTrace + "-" + aSpan + "-03":                   true,
		"01-" + aTrace + "-" + aSpan + "-01-more":              true,
		"00-" + aTrace + "-" + aSpan + "-00":                   false, // not recorded
		"00-" + aTrace + "-" + aSpan + "-01-more":              false,
		"01-" + aTrace + "-" + aSpan + "-01more":               false,
		"ff-" + aTrace + "-" + aSpan + "-01":                   false,
		"00-" + strings.ToUpper(aTrace) + "-" + aSpan + "-01":  false,
		"00-" + strings.Repeat("0", 32) + "-" + aSpan + "-01":  false,
		"00-" + aTrace + "-" + strings.Repeat("0", 16) + "-01": false,
		"00-" + aTrace + "_" + aSpan + "-01":                   false,
		"":                                                     false, "00-": false,
	} {
		if tr, p, ok := parseTraceparent([]byte(v)); ok != want || ok && (tr != aTrace || p != aSpan) {
			t.Errorf("%q: %q %q %v", v, tr, p, ok)
		}
	}
}

// TestSniffer compares with net/http: random requests in random pieces.
func TestSniffer(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for run := range 3000 {
		var b bytes.Buffer
		var want []string
		for i := range 1 + r.Intn(6) {
			traced := r.Intn(3) > 0
			kind, minor := r.Intn(3), 1
			if kind < 2 { // HTTP/1.0 has no chunks
				minor = r.Intn(2)
			}
			method, path := []string{"GET", "POST", "DELETE"}[r.Intn(3)], "/"+strings.Repeat("p", r.Intn(maxSightPath))
			fmt.Fprintf(&b, "%s %s%s HTTP/1.%d\r\nHost: x\r\n", method, path, []string{"", "?", "?q=/healthz?" + strings.Repeat("q", r.Intn(1000))}[r.Intn(3)], minor)
			if r.Intn(4) == 0 {
				fmt.Fprintf(&b, "Cookie: %s\r\n", strings.Repeat("c", r.Intn(40000)))
			}
			if traced {
				fmt.Fprintf(&b, "%s:%s00-%032x-%016x-01\r\n", []string{"traceparent", "Traceparent", "TRACEPARENT"}[r.Intn(3)], []string{"", " ", "\t "}[r.Intn(3)], i+1, i+1)
				want = append(want, asked(fmt.Sprintf("%032x/%016x", i+1, i+1), method, path))
			}
			// A body that looks like a request must not count.
			body := strings.Repeat("GET / HTTP/1.1\r\ntraceparent: 00-"+aTrace+"-"+aSpan+"-01\r\n\r\n", r.Intn(4))
			switch kind {
			case 0:
				b.WriteString("\r\n")
			case 1:
				fmt.Fprintf(&b, "content-length: %d\r\n\r\n%s", len(body), body)
			case 2:
				b.WriteString("Transfer-Encoding: chunked\r\n\r\n")
				for len(body) > 0 {
					n := 1 + r.Intn(len(body))
					fmt.Fprintf(&b, "%x;x=y\r\n%s\r\n", n, body[:n])
					body = body[n:]
				}
				b.WriteString("0\r\nA-Trailer: 1\r\n\r\n")
			}
		}
		in := b.String()
		// The test itself has to make valid requests.
		var ref []string
		for br := bufio.NewReader(strings.NewReader(in)); ; {
			q, err := http.ReadRequest(br)
			if err != nil {
				break
			}
			io.Copy(io.Discard, q.Body)
			if v := q.Header.Get("traceparent"); v != "" {
				ref = append(ref, asked(v[3:35]+"/"+v[36:52], q.Method, q.URL.Path))
			}
		}
		if !slices.Equal(ref, want) {
			t.Fatalf("net/http found %q, not %q", ref, want)
		}
		var pieces []string
		for most := 1 + r.Intn(3000); len(in) > 0; {
			n := min(len(in), 1+r.Intn(most))
			pieces, in = append(pieces, in[:n]), in[n:]
		}
		if got := sniffAsks(&sniffer{}, pieces...); !slices.Equal(got, want) {
			t.Fatalf("run %d: %q, want %q", run, got, want)
		}
	}
}

func TestPathOf(t *testing.T) {
	long := "/" + strings.Repeat("a", maxSightPath-9) + "/healthz"
	for target, want := range map[string]string{
		"/healthz": "/healthz", "/healthz?full=1": "/healthz", "/?next=http://x/healthz": "/", "/a://b/c": "/a://b/c",
		"http://me:secret@api:80/healthz?x": "/healthz", "http://api": "", "api:443": "", "*": "", "": "", "?": "",
		long: long, long + "y": "", // not cut, as that would look like a health check
	} {
		if got := pathOf([]byte(target)); string(got) != want {
			t.Errorf("%q: %q, want %q", target, got, want)
		}
	}
}

func TestSnifferLost(t *testing.T) {
	q := "GET / HTTP/1.1\r\ntraceparent: 00-" + aTrace + "-" + aSpan + "-01\r\n\r\n"
	one := []string{aTrace + "/" + aSpan}
	for name, x := range map[string]struct {
		pieces []string
		want   []string
	}{
		"joined later":     {[]string{"t of a body", q}, one},
		"another protocol": {[]string{"\x00\x01\x02\n", "PING\r\n", "SELECT 1\n", strings.Repeat("A", 100000)}, nil},
		"HTTP/2":           {[]string{"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n", "\x00\x00\x04"}, nil},
		"bad length":       {[]string{"POST / HTTP/1.1\r\nContent-Length: -1\r\n\r\n" + q, q}, one},
		"upgrade":          {[]string{"GET /ws HTTP/1.1\r\nUpgrade: websocket\r\n\r\n", "\x81\x05hello"}, nil},
		"endless line":     {[]string{"GET /" + strings.Repeat("a", 20000), strings.Repeat("a", 20000)}, nil},
		"twice":            {[]string{strings.Replace(q, "\r\n\r\n", "\r\n"+q[16:], 1)}, one},
	} {
		s := &sniffer{}
		if got := sniff(s, x.pieces...); !slices.Equal(got, x.want) {
			t.Errorf("%s: %q, want %q", name, got, x.want)
		}
		if cap(s.line) > 2*maxSniffLine {
			t.Errorf("%s: keeps %d bytes", name, cap(s.line))
		}
	}
}

func FuzzSniffer(f *testing.F) {
	f.Add([]byte("POST / HTTP/1.1\r\nTransfer-Encoding: chunked\r\ntraceparent: 00-"+aTrace+"-"+aSpan+"-01\r\n\r\n3\r\nabc\r\n0\r\n\r\n"), uint16(7))
	f.Add([]byte("GET / HTTP/1.1\r\nContent-Length: 4611686018427387903\r\n\r\nx"), uint16(1))
	f.Fuzz(func(t *testing.T, b []byte, size uint16) {
		s := &sniffer{all: size%2 == 0}
		for n := int(size) + 1; len(b) > 0; b = b[min(n, len(b)):] {
			s.feed(b[:min(n, len(b))], func(x Sighting) {
				untraced := s.all && x.Trace == "" && x.Parent == ""
				if !untraced && (len(x.Trace) != 32 || len(x.Parent) != 16) || len(x.Method) > maxSightMethod || len(x.Path) > maxSightPath {
					t.Errorf("%+v", x)
				}
			})
		}
	})
}

func BenchmarkSniffer(b *testing.B) {
	q := []byte("GET /items/42 HTTP/1.1\r\nHost: api:8080\r\nUser-Agent: Go-http-client/1.1\r\nAccept: */*\r\nAccept-Encoding: gzip\r\ntraceparent: 00-" + aTrace + "-" + aSpan + "-01\r\n\r\n")
	b.ReportAllocs()
	s := &sniffer{}
	for b.Loop() {
		s.feed(q, func(Sighting) {})
	}
}

// With all, requests without a trace are reported too, once each, with what
// they ask for.
func TestSnifferAll(t *testing.T) {
	traced := "GET /a HTTP/1.1\r\ntraceparent: 00-" + aTrace + "-" + aSpan + "-01\r\n\r\n"
	unsampled := "GET /b HTTP/1.1\r\ntraceparent: 00-" + aTrace + "-" + aSpan + "-00\r\n\r\n"
	plain := "POST /c?x=1 HTTP/1.1\r\nContent-Length: 3\r\n\r\nabc"
	chunked := "PUT /d HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\nA-Trailer: 1\r\n\r\n"
	long := "GET /" + strings.Repeat("l", maxSightPath) + " HTTP/1.1\r\n\r\n"
	in := traced + unsampled + plain + chunked + long + plain
	want := []string{asked(aTrace+"/"+aSpan, "GET", "/a"), asked("/", "GET", "/b"), asked("/", "POST", "/c"),
		asked("/", "PUT", "/d"), asked("/", "", ""), asked("/", "POST", "/c")}
	for _, size := range []int{1, 7, 100, len(in)} {
		var pieces []string
		for s := in; len(s) > 0; s = s[min(size, len(s)):] {
			pieces = append(pieces, s[:min(size, len(s))])
		}
		if got := sniffAsks(&sniffer{all: true}, pieces...); !slices.Equal(got, want) {
			t.Errorf("pieces of %d: %q, want %q", size, got, want)
		}
	}
	if got := sniffAsks(&sniffer{}, in); !slices.Equal(got, want[:1]) {
		t.Errorf("without all: %q", got)
	}
	// all is kept when the sniffer starts over.
	s := &sniffer{all: true}
	if got := sniffAsks(s, "\x00not HTTP\n", plain); !slices.Equal(got, []string{asked("/", "POST", "/c")}) {
		t.Errorf("after another protocol: %q", got)
	}
}
