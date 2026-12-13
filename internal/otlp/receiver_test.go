package otlp

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func str(s string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
}

func request(spans ...*tracepb.Span) *collectorpb.ExportTraceServiceRequest {
	return &collectorpb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource:   &resourcepb.Resource{Attributes: []*commonpb.KeyValue{{Key: "service.name", Value: str("web")}}},
		ScopeSpans: []*tracepb.ScopeSpans{{Scope: &commonpb.InstrumentationScope{Name: "lib"}, Spans: spans}},
	}}}
}

func testSpan() *tracepb.Span {
	return &tracepb.Span{
		TraceId: bytes.Repeat([]byte{0xab}, 16), SpanId: bytes.Repeat([]byte{1}, 8), ParentSpanId: bytes.Repeat([]byte{2}, 8),
		Name: "GET /", Kind: tracepb.Span_SPAN_KIND_SERVER, StartTimeUnixNano: 1000, EndTimeUnixNano: 3000,
		Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "bad"},
		Attributes: []*commonpb.KeyValue{
			{Key: "a", Value: str("x")},
			{Key: "n", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 200}}},
			{Key: "l", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{str("p"), str("q")}}}}},
		},
		Events: []*tracepb.Span_Event{{Name: "e", TimeUnixNano: 2000}},
		Links:  []*tracepb.Span_Link{{TraceId: bytes.Repeat([]byte{3}, 16), SpanId: bytes.Repeat([]byte{4}, 8)}},
	}
}

const wantSpan = `{Trace:abababababababababababababababab ID:0101010101010101 Parent:0202020202020202 Name:GET / Kind:server Service:web Scope:lib Start:1000 End:3000 Error:true Message:bad ` +
	`Attrs:[{K:a V:x} {K:n V:200} {K:l V:["p", "q"]}] Events:[{At:2000 Name:e Attrs:[]}] Links:[{Trace:03030303030303030303030303030303 ID:0404040404040404}] Cut:false From:<nil> Used:<nil>}`

// start returns a receiver, its batches and an HTTP client for it.
func start(t *testing.T) (*Receiver, chan Batch, *http.Client) {
	got := make(chan Batch, 100)
	r := NewReceiver(func(b Batch) { got <- b })
	c := &http.Client{Transport: &http.Transport{DialContext: r.dial(HTTPPort)}}
	t.Cleanup(c.CloseIdleConnections)
	return r, got, c
}

func (r *Receiver) dial(port uint16) func(context.Context, string, string) (net.Conn, error) {
	return func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		go r.Port(port)(b)
		return a, nil
	}
}

func expect(t *testing.T, name string, got chan Batch) {
	t.Helper()
	select {
	case b := <-got:
		if len(b.Spans) != 1 || fmt.Sprintf("%+v", b.Spans[0]) != wantSpan {
			t.Errorf("%s: %+v, want\n%s", name, b, wantSpan)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("%s: nothing arrived", name)
	}
}

func zip(b []byte) []byte {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	w.Write(b)
	w.Close()
	return z.Bytes()
}

func TestHTTP(t *testing.T) {
	_, got, c := start(t)
	pb, _ := proto.Marshal(request(testSpan()))
	const js = `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"web"}}]},"scopeSpans":[{"scope":{"name":"lib"},"spans":[{
		"traceId":"ABABABABABABABABABABABABABABABAB","spanId":"0101010101010101","parentSpanId":"0202020202020202","name":"GET /","kind":2,"new":[1],
		"startTimeUnixNano":"1000","endTimeUnixNano":"3000","status":{"code":2,"message":"bad"},
		"attributes":[{"key":"a","value":{"stringValue":"x"}},{"key":"n","value":{"intValue":"200"}},{"key":"l","value":{"arrayValue":{"values":[{"stringValue":"p"},{"stringValue":"q"}]}}}],
		"events":[{"timeUnixNano":"2000","name":"e"}],"links":[{"traceId":"03030303030303030303030303030303","spanId":"0404040404040404"}]}]}]}]}`
	for _, v := range []struct {
		name, path, kind, encoding string
		body                       []byte
		code                       int
		arrives                    bool
	}{
		{"protobuf", "/v1/traces", "application/x-protobuf", "", pb, 200, true},
		{"gzip", "/v1/traces", "application/x-protobuf", "gzip", zip(pb), 200, true},
		{"JSON", "/v1/traces", "application/json; charset=utf-8", "", []byte(js), 200, true},
		{"metrics", "/v1/metrics", "application/x-protobuf", "", []byte("anything"), 200, false},
		{"damaged", "/v1/traces", "application/x-protobuf", "", []byte("anything"), 400, false},
		{"damaged JSON", "/v1/traces", "application/json", "", []byte("{"), 400, false},
		{"gzip bomb", "/v1/traces", "application/x-protobuf", "gzip", zip(make([]byte, 50<<20)), 413, false},
		{"other type", "/v1/traces", "text/plain", "", pb, 415, false},
		{"other path", "/", "application/json", "", pb, 404, false},
	} {
		q, _ := http.NewRequest("POST", "http://localhost:4318"+v.path, bytes.NewReader(v.body))
		q.Header.Set("Content-Type", v.kind)
		if v.encoding != "" {
			q.Header.Set("Content-Encoding", v.encoding)
		}
		res, err := c.Do(q)
		if err != nil {
			t.Fatalf("%s: %v", v.name, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != v.code {
			t.Errorf("%s: status %d %s", v.name, res.StatusCode, b)
		}
		if v.arrives {
			expect(t, v.name, got)
		}
	}
	if len(got) > 0 {
		t.Errorf("unexpected spans: %+v", <-got)
	}
}

func TestGRPC(t *testing.T) {
	r, got, _ := start(t)
	dial := r.dial(GRPCPort)
	cc, err := grpc.NewClient("passthrough:///localhost:4317", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, a string) (net.Conn, error) { return dial(ctx, "", a) }))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, o := range [][]grpc.CallOption{nil, {grpc.UseCompressor("gzip")}} {
		if _, err := collectorpb.NewTraceServiceClient(cc).Export(ctx, request(testSpan()), o...); err != nil {
			t.Fatal(err)
		}
		expect(t, "gRPC", got)
	}
	// Any message will do for what is ignored.
	if err := cc.Invoke(ctx, "/opentelemetry.proto.collector.logs.v1.LogsService/Export", request(testSpan()), &emptypb.Empty{}); err != nil {
		t.Error("logs:", err)
	}
	if err := cc.Invoke(ctx, "/other.Service/Export", &emptypb.Empty{}, &emptypb.Empty{}); err == nil {
		t.Error("an unknown service was accepted")
	}
}

func TestLimits(t *testing.T) {
	in := testSpan()
	in.Name = strings.Repeat("日", 200)
	deep := str("x")
	for range 100 {
		deep = &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{deep, deep}}}}
	}
	in.Attributes = []*commonpb.KeyValue{{Key: "deep", Value: deep}, {Key: "none"}}
	for range 200 {
		in.Attributes = append(in.Attributes, &commonpb.KeyValue{Key: "k", Value: str(strings.Repeat("v", 10_000))})
		in.Events = append(in.Events, &tracepb.Span_Event{Name: "e", Attributes: in.Attributes[:1]})
	}
	s, ok := convert(in, "web", "lib")
	if !ok || !s.Cut || s.Size() > 64<<10 || s.Name != strings.Repeat("日", 85) || len(s.Events) > maxEvents {
		t.Errorf("%v, cut %v, size %d, name %q, %d events", ok, s.Cut, s.Size(), s.Name, len(s.Events))
	}
	for name, f := range map[string]func(*tracepb.Span){
		"no trace":   func(s *tracepb.Span) { s.TraceId = nil },
		"zero span":  func(s *tracepb.Span) { s.SpanId = make([]byte, 8) },
		"late start": func(s *tracepb.Span) { s.StartTimeUnixNano = 1 << 63 },
	} {
		in := testSpan()
		f(in)
		if _, ok := convert(in, "", ""); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	in = testSpan()
	in.EndTimeUnixNano = 0
	if s, _ := convert(in, "", ""); s.End != s.Start {
		t.Errorf("ends at %d", s.End)
	}
}

// TestSlowTaker checks that senders do not wait for whoever takes the spans.
func TestSlowTaker(t *testing.T) {
	hold := make(chan struct{})
	total := 0
	done := make(chan struct{})
	const n = 3 * maxBurst
	r := NewReceiver(func(b Batch) {
		<-hold
		if total += len(b.Spans) + b.Dropped; total == n {
			close(done)
		}
	})
	go r.pass()
	in := make([]*tracepb.Span, n/10)
	for i := range in {
		in[i] = testSpan()
	}
	begin := time.Now()
	for range 10 {
		r.add(request(in...).ResourceSpans)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	r.mu.Lock()
	if r.size > maxQueue || r.dropped == 0 {
		t.Errorf("queue of %d bytes, %d dropped", r.size, r.dropped)
	}
	r.mu.Unlock()
	close(hold)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Errorf("%d of %d spans are accounted for", total, n)
	}
}

func FuzzJSON(f *testing.F) {
	f.Add([]byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"03030303030303030303030303030303"}]}]}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		if out, err := base64IDs(b); err == nil && len(out) == 0 {
			t.Error("empty")
		}
	})
}
