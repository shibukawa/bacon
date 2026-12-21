package shim

import (
	"bufio"
	"bytes"
	json "github.com/goccy/go-json"
	"testing"
)

// The messages that go most often: output of a process (a log line) and the
// acknowledgement of it.
var (
	benchData = message{Op: opData, ID: 7, Stream: 1, Data: []byte(`10.89.255.254 - - [22/Dec/2026:07:47:26 +0000] "GET / HTTP/1.1" 200 615 "-" "Go-http-client/1.1" "-"` + "\n")}
	benchAck  = message{Op: opAck, ID: 7, Size: 97}
)

func BenchmarkMarshal(b *testing.B) {
	for _, m := range []struct {
		name string
		m    message
	}{{"data", benchData}, {"ack", benchAck}} {
		b.Run(m.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := json.Marshal(m.m); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRoundTrip(b *testing.B) {
	for _, m := range []struct {
		name string
		m    message
	}{{"data", benchData}, {"ack", benchAck}} {
		b.Run(m.name, func(b *testing.B) {
			var w bytes.Buffer
			c := &conn{w: &w}
			c.send(m.m)
			one := bytes.Clone(w.Bytes())
			br := bytes.NewReader(one)
			r := bufio.NewReader(br)
			b.ReportAllocs()
			for b.Loop() {
				w.Reset()
				if err := c.send(m.m); err != nil {
					b.Fatal(err)
				}
				br.Reset(one)
				r.Reset(br)
				if _, err := receive(r); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkUnmarshal(b *testing.B) {
	for _, m := range []struct {
		name string
		m    message
	}{{"data", benchData}, {"ack", benchAck}} {
		b.Run(m.name, func(b *testing.B) {
			js, _ := json.Marshal(m.m)
			b.ReportAllocs()
			for b.Loop() {
				var got message
				if err := json.Unmarshal(js, &got); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
