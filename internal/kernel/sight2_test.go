package kernel

import (
	"bytes"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// h2Client writes what a client sends.
type h2Client struct {
	b      bytes.Buffer
	fr     *http2.Framer
	block  bytes.Buffer
	enc    *hpack.Encoder
	stream uint32
}

func newH2Client() *h2Client {
	c := &h2Client{stream: 1}
	c.fr = http2.NewFramer(&c.b, nil)
	c.enc = hpack.NewEncoder(&c.block)
	return c
}

func (c *h2Client) headers(r *rand.Rand, stream uint32, end bool, fields ...hpack.HeaderField) {
	c.block.Reset()
	for _, f := range fields {
		c.enc.WriteField(f)
	}
	b := c.block.Bytes()
	p := http2.HeadersFrameParam{StreamID: stream, EndStream: end}
	if r != nil && r.Intn(4) == 0 {
		p.PadLength = uint8(r.Intn(256))
	}
	if r != nil && r.Intn(4) == 0 {
		p.Priority = http2.PriorityParam{StreamDep: 3, Weight: 9}
	}
	cut := func() []byte {
		n := len(b)
		if r != nil && r.Intn(3) == 0 {
			n = r.Intn(n + 1)
		}
		n = min(n, 16000)
		part := b[:n]
		b = b[n:]
		return part
	}
	p.BlockFragment = cut()
	p.EndHeaders = len(b) == 0
	c.fr.WriteHeaders(p)
	for len(b) > 0 {
		part := cut()
		c.fr.WriteContinuation(stream, len(b) == 0, part)
	}
}

func traceparent(n int) string { return fmt.Sprintf("00-%032x-%016x-01", n, n) }

// TestHTTP2Sniffer compares with the encoder of x/net: random requests in
// random pieces, also when the connection is not followed from the start.
func TestHTTP2Sniffer(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	joined, asks := 0, 0
	for run := range 3000 {
		c := newH2Client()
		if r.Intn(3) == 0 {
			c.enc.SetMaxDynamicTableSize(uint32(r.Intn(4096)))
		}
		type request struct {
			at  int // bytes before it
			id  string
			ask string
			old bool // has the value of an earlier request
		}
		var want []request
		c.b.WriteString(http2.ClientPreface)
		c.fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 1 << 20})
		bounds := []int{c.b.Len()}
		n := 0
		for range 1 + r.Intn(40) {
			switch r.Intn(8) {
			case 0:
				c.fr.WritePing(r.Intn(2) == 0, [8]byte{1})
			case 1:
				c.fr.WriteWindowUpdate(0, 100)
			case 2:
				c.fr.WriteRSTStream(c.stream, http2.ErrCodeCancel)
			case 3:
				c.fr.WriteRawFrame(0x20, 0xff, 7, []byte("an extension"))
			default:
				at := c.b.Len()
				method, path := []string{"GET", "POST", "HEAD"}[r.Intn(3)], []string{"/", "/index.html", "/healthz", "/grpc.health.v1.Health/Check", "/" + strings.Repeat("~", r.Intn(maxSightPath))}[r.Intn(5)]
				fields := []hpack.HeaderField{{Name: ":method", Value: method}, {Name: ":path", Value: path + []string{"", "?" + strings.Repeat("|", r.Intn(3000))}[r.Intn(2)]}, {Name: ":scheme", Value: "http"}}
				if r.Intn(3) == 0 {
					fields = append(fields, hpack.HeaderField{Name: "cookie", Value: strings.Repeat("c", r.Intn(30000)), Sensitive: r.Intn(2) == 0})
				}
				if r.Intn(3) > 0 {
					old := n > 0 && r.Intn(5) == 0
					if !old {
						n++
					}
					fields = append(fields, hpack.HeaderField{Name: "traceparent", Value: traceparent(n), Sensitive: r.Intn(4) == 0})
					want = append(want, request{at, fmt.Sprintf("%032x/%016x", n, n), method + " " + path, old})
				} else if r.Intn(3) == 0 {
					fields = append(fields, hpack.HeaderField{Name: "traceparent", Value: strings.TrimSuffix(traceparent(999), "1") + "0"})
				}
				fields = append(fields, hpack.HeaderField{Name: "x-a", Value: fmt.Sprint(r.Intn(20))})
				c.headers(r, c.stream, false, fields...)
				if r.Intn(2) == 0 {
					// A body that looks like frames must not count.
					c.fr.WriteData(c.stream, false, c.b.Bytes()[:min(c.b.Len(), r.Intn(16000))])
				}
				if r.Intn(6) == 0 {
					c.headers(r, c.stream, true, hpack.HeaderField{Name: "traceparent", Value: traceparent(1000)}) // after the body
				}
				c.stream += 2
			}
			bounds = append(bounds, c.b.Len())
		}
		pieces := func(in string) (out []string) {
			for most := 1 + r.Intn(3000); len(in) > 0; {
				n := min(len(in), 1+r.Intn(most))
				out, in = append(out, in[:n]), in[n:]
			}
			return out
		}
		var all []string
		for _, q := range want {
			all = append(all, q.id+" "+q.ask)
		}
		in := c.b.String()
		if got := sniffAsks(&sniffer{}, pieces(in)...); !slices.Equal(got, all) {
			t.Fatalf("run %d: %q, want %q", run, got, all)
		}

		// From the middle on. The first piece has a complete head of a frame.
		from := bounds[r.Intn(len(bounds))]
		if len(in)-from < frameHead || in[from+3] == 0x20 { // it does not start with an extension
			continue
		}
		s := &sniffer{state: snLost}
		got := sniffAsks(s, append([]string{in[from : from+frameHead]}, pieces(in[from+frameHead:])...)...)
		for _, q := range want {
			if q.at < from {
				continue
			}
			// What was in the table before is not known, but never wrong.
			if len(got) > 0 && (got[0] == q.id+" "+q.ask || got[0] == asked(q.id, "", "")) {
				if got[0] != asked(q.id, "", "") {
					asks++
				}
				got = got[1:]
				joined++
			} else if !q.old { // its value may be in the table, from before
				t.Fatalf("run %d from %d: %q not found, next is %q", run, from, q.id, got)
			}
		}
		// Headers after a body cannot be told from a request if that came before.
		got = slices.DeleteFunc(got, func(s string) bool { return strings.HasPrefix(s, fmt.Sprintf("%032x/%016x", 1000, 1000)) })
		if len(got) > 0 {
			t.Fatalf("run %d from %d: also found %q", run, from, got)
		}
	}
	if joined < 1000 || asks < joined/2 {
		t.Errorf("only %d requests were found from the middle on, and the path of %d", joined, asks)
	}
}

func TestHTTP2SnifferLost(t *testing.T) {
	call := func(c *h2Client, n int) string {
		c.b.Reset()
		c.headers(nil, c.stream, false, hpack.HeaderField{Name: ":path", Value: "/s/m"}, hpack.HeaderField{Name: "traceparent", Value: traceparent(n)})
		c.stream += 2
		return c.b.String()
	}
	id := func(n int) string { return fmt.Sprintf("%032x/%016x", n, n) }
	c := newH2Client()
	first, second, third := call(c, 1), call(c, 2), call(c, 3)
	for name, x := range map[string]struct {
		pieces []string
		want   []string
	}{
		"upgrade from HTTP/1":   {[]string{"GET / HTTP/1.1\r\nUpgrade: h2c\r\n\r\n", http2.ClientPreface + first}, []string{id(1)}},
		"in a body first":       {[]string{"some of a body", "\x00\x00\x00", second, third}, []string{id(2), id(3)}},
		"a frame of no client":  {[]string{http2.ClientPreface + first + "\x00\x00\x04\x05\x04\x00\x00\x00\x01abcd", second}, []string{id(1), id(2)}},
		"headers are cut short": {[]string{http2.ClientPreface + "\x00\x00\x01\x01\x04\x00\x00\x00\x01\x40", second}, []string{id(2)}},
		"endless headers":       {[]string{http2.ClientPreface + "\x00\x00\x00\x01\x00\x00\x00\x00\x01" + strings.Repeat("\x00\x40\x00\x09\x00\x00\x00\x00\x01"+strings.Repeat("a", 1<<14), 5), third}, []string{id(3)}},
		"zeros":                 {[]string{strings.Repeat("\x00", 1000), strings.Repeat("\x00", 10)}, nil},
	} {
		s := &sniffer{}
		if got := sniff(s, x.pieces...); !slices.Equal(got, x.want) {
			t.Errorf("%s: %q, want %q", name, got, x.want)
		}
	}

	// Many different headers do not take more and more memory.
	s := &sniffer{state: snLost}
	for i := range 5000 {
		if got := sniff(s, call(c, i+10)); !slices.Equal(got, []string{id(i + 10)}) {
			t.Fatalf("%d: %q", i, got)
		}
	}
	if n := cap(s.h2.table); n > 4*maxHTTP2Table {
		t.Errorf("%d entries", n)
	}
}

// TestHTTP2Asks has names in all forms, which the encoder of x/net does not use.
func TestHTTP2Asks(t *testing.T) {
	str := func(huff bool, s string) string {
		b := []byte(s)
		if huff {
			b = hpack.AppendHuffmanString(nil, s)
		}
		if len(b) > 126 {
			t.Fatal("too long for this test")
		}
		return string(append([]byte{byte(len(b)) | map[bool]byte{true: 0x80}[huff]}, b...))
	}
	for _, huff := range []bool{false, true} {
		tp := "\x00" + str(huff, "traceparent") + str(huff, traceparent(1))
		for name, x := range map[string]struct{ block, method, path string }{
			"new names":   {"\x00" + str(huff, ":method") + str(huff, "HEAD") + "\x10" + str(huff, ":path") + str(huff, "/healthz?a") + tp, "HEAD", "/healthz"},
			"known names": {"\x02" + str(huff, "PUT") + "\x04" + str(huff, "/a") + tp, "PUT", "/a"},
			"static":      {"\x82\x85" + tp, "GET", "/index.html"},
			"last":        {tp + "\x83\x84", "POST", "/"},
			"no method":   {"\x04" + str(huff, "/healthz") + tp, "", ""},
			"long method": {"\x02" + str(huff, strings.Repeat("A", maxSightMethod+1)) + "\x84" + tp, "", ""},
			"no path":     {"\x82\xbe" + tp, "", ""}, // it was sent before
		} {
			got, ok := (&http2Sniffer{}).read([]byte(x.block))
			want := Sighting{Trace: fmt.Sprintf("%032x", 1), Parent: fmt.Sprintf("%016x", 1), Method: x.method, Path: x.path}
			if !ok || got != want {
				t.Errorf("%s: %+v %v, want %+v", name, got, ok, want)
			}
		}
	}
}

func FuzzHTTP2Sniffer(f *testing.F) {
	c := newH2Client()
	c.headers(rand.New(rand.NewSource(3)), 1, false, hpack.HeaderField{Name: "traceparent", Value: traceparent(1)}, hpack.HeaderField{Name: "a", Value: "b", Sensitive: true})
	c.fr.WriteData(1, true, []byte("x"))
	c.headers(nil, 3, true, hpack.HeaderField{Name: "traceparent", Value: traceparent(1)})
	f.Add(c.b.Bytes(), uint16(7), true)
	f.Add(c.b.Bytes(), uint16(1000), false)
	f.Fuzz(func(t *testing.T, b []byte, size uint16, lost bool) {
		s := &sniffer{}
		if lost {
			s.lose()
		} else {
			s.feed([]byte(http2.ClientPreface), nil)
		}
		for n := int(size) + 1; len(b) > 0; b = b[min(n, len(b)):] {
			s.feed(b[:min(n, len(b))], func(x Sighting) {
				if len(x.Trace) != 32 || len(x.Parent) != 16 || len(x.Method) > maxSightMethod || len(x.Path) > maxSightPath {
					t.Errorf("%+v", x)
				}
			})
			if s.h2 != nil && len(s.h2.block) > maxHTTP2Block {
				t.Error(len(s.h2.block))
			}
		}
	})
}

func BenchmarkHTTP2Sniffer(b *testing.B) {
	c := newH2Client()
	var in [][]byte
	for i := range 100 {
		c.b.Reset()
		c.headers(nil, uint32(2*i+1), false, hpack.HeaderField{Name: ":method", Value: "POST"}, hpack.HeaderField{Name: ":scheme", Value: "http"},
			hpack.HeaderField{Name: ":path", Value: "/shop.Catalog/Get"}, hpack.HeaderField{Name: ":authority", Value: "api:50051"},
			hpack.HeaderField{Name: "content-type", Value: "application/grpc"}, hpack.HeaderField{Name: "user-agent", Value: "grpc-go/1.85.1"},
			hpack.HeaderField{Name: "te", Value: "trailers"}, hpack.HeaderField{Name: "traceparent", Value: traceparent(i + 1)})
		c.fr.WriteData(uint32(2*i+1), true, make([]byte, 100))
		in = append(in, bytes.Clone(c.b.Bytes()))
	}
	b.ReportAllocs()
	s := &sniffer{state: snLost}
	for i := 0; b.Loop(); i++ {
		s.feed(in[i%100], func(Sighting) {})
	}
}

func TestHTTP2SnifferAll(t *testing.T) {
	c := newH2Client()
	c.b.WriteString(http2.ClientPreface)
	c.headers(nil, 1, true, hpack.HeaderField{Name: ":method", Value: "POST"}, hpack.HeaderField{Name: ":path", Value: "/shop.Catalog/Get"})
	c.headers(nil, 3, true, hpack.HeaderField{Name: ":method", Value: "GET"}, hpack.HeaderField{Name: ":path", Value: "/x"},
		hpack.HeaderField{Name: "traceparent", Value: traceparent(1)})
	want := []string{asked("/", "POST", "/shop.Catalog/Get"), asked(fmt.Sprintf("%032x/%016x", 1, 1), "GET", "/x")}
	if got := sniffAsks(&sniffer{all: true}, c.b.String()); !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if got := sniffAsks(&sniffer{}, c.b.String()); !slices.Equal(got, want[1:]) {
		t.Errorf("without all: %q", got)
	}
}
