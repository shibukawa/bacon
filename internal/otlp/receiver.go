package otlp

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // collectors use it
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The ports to which OpenTelemetry SDKs send by default.
const (
	GRPCPort = 4317
	HTTPPort = 4318
)

const (
	maxRequest = 4 << 20  // bytes, uncompressed
	maxQueue   = 16 << 20 // bytes of spans that were not passed on yet
	maxBatch   = 1 << 20
	maxRate    = 2000 // spans per second over a longer time
	maxBurst   = 10 * maxRate
)

// Batch is a number of spans of one container.
type Batch struct {
	Spans   []Span
	Relayed bool `json:",omitempty"` // by the container, for others that Span.From names
	Dropped int  `json:",omitempty"` // spans that were over a limit
}

// Request is the body of a POST to /v1/traces.
type Request struct {
	Type, Encoding string // of the content
	Body           []byte
}

// Receiver answers the programs of a container. They always get a success and
// never wait for whoever takes the spans: what does not fit is dropped.
type Receiver struct {
	// Relay is set before the first use if whoever sends is a collector.
	Relay bool
	// Forward, if it is set before the first use, gets each request with spans
	// as it came. It must not keep the sender waiting.
	Forward func(Request)

	emit  func(Batch)
	start sync.Once
	grpc  chan net.Conn
	http  chan net.Conn
	busy  chan struct{} // limits the requests that are decoded at a time
	wake  chan struct{}

	mu      sync.Mutex
	queue   []Span
	size    int
	dropped int
	tokens  float64
	filled  time.Time // when tokens was right
}

// NewReceiver returns a receiver that passes what it gets to emit, in one
// goroutine. It takes no resources until it is used.
func NewReceiver(emit func(Batch)) *Receiver {
	return &Receiver{
		emit: emit, grpc: make(chan net.Conn), http: make(chan net.Conn), busy: make(chan struct{}, 4),
		wake: make(chan struct{}, 1), tokens: maxBurst, filled: time.Now(),
	}
}

// Port returns what serves connections to a port, or nil.
func (r *Receiver) Port(port uint16) func(net.Conn) {
	switch port {
	case GRPCPort:
		return func(c net.Conn) { r.start.Do(r.run); r.grpc <- c }
	case HTTPPort:
		return func(c net.Conn) { r.start.Do(r.run); r.http <- c }
	}
	return nil
}

// connListener is a net.Listener for connections that come from elsewhere.
type connListener chan net.Conn

func (l connListener) Accept() (net.Conn, error) { return <-l, nil }
func (l connListener) Close() error              { return nil }
func (l connListener) Addr() net.Addr            { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// The servers run until the process of the container ends.
func (r *Receiver) run() {
	g := grpc.NewServer(grpc.MaxRecvMsgSize(maxRequest), grpc.MaxConcurrentStreams(16), grpc.UnknownServiceHandler(ignore))
	collectorpb.RegisterTraceServiceServer(g, &traceService{r: r})
	go g.Serve(connListener(r.grpc))
	h := &http.Server{
		Handler: r, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 5 * time.Minute,
		MaxHeaderBytes: 64 << 10, ErrorLog: log.New(io.Discard, "", 0),
	}
	go h.Serve(connListener(r.http))
	go r.pass()
}

type traceService struct {
	collectorpb.UnimplementedTraceServiceServer
	r *Receiver
}

func (t *traceService) Export(ctx context.Context, q *collectorpb.ExportTraceServiceRequest) (*collectorpb.ExportTraceServiceResponse, error) {
	t.r.busy <- struct{}{}
	defer func() { <-t.r.busy }()
	if t.r.Forward != nil {
		if b, err := proto.Marshal(q); err == nil {
			t.r.Forward(Request{Type: "application/x-protobuf", Body: b})
		}
	}
	t.r.add(q.GetResourceSpans())
	return &collectorpb.ExportTraceServiceResponse{}, nil
}

// ignore accepts metrics and logs, which are not used. SDKs would report
// errors all the time otherwise.
func ignore(_ any, s grpc.ServerStream) error {
	m, _ := grpc.MethodFromServerStream(s)
	if !strings.HasPrefix(m, "/opentelemetry.proto.collector.") || !strings.HasSuffix(m, "/Export") {
		return status.Error(codes.Unimplemented, "unknown method "+m)
	}
	if err := s.RecvMsg(&emptypb.Empty{}); err != nil {
		return err
	}
	return s.SendMsg(&emptypb.Empty{})
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	switch q.URL.Path {
	case "/v1/traces", "/v1/metrics", "/v1/logs":
	default:
		http.NotFound(w, q)
		return
	}
	if q.Method != "POST" {
		w.Header().Set("Allow", "POST")
		http.Error(w, "only POST is possible", 405)
		return
	}
	kind, _, _ := mime.ParseMediaType(q.Header.Get("Content-Type"))
	if kind != "application/json" && kind != "application/x-protobuf" {
		http.Error(w, "the content type has to be application/x-protobuf or application/json", 415)
		return
	}
	if q.URL.Path == "/v1/traces" {
		if code, err := r.traces(q, kind == "application/json"); err != nil {
			http.Error(w, err.Error(), code)
			return
		}
	} else {
		io.Copy(io.Discard, io.LimitReader(q.Body, 16*maxRequest))
	}
	w.Header().Set("Content-Type", kind)
	if kind == "application/json" {
		io.WriteString(w, "{}")
	} // An empty message of protobuf has no bytes.
}

func (r *Receiver) traces(q *http.Request, isJSON bool) (int, error) {
	r.busy <- struct{}{}
	defer func() { <-r.busy }()
	read := func(r io.Reader) ([]byte, int, error) {
		b, err := io.ReadAll(io.LimitReader(r, maxRequest+1))
		if err != nil {
			return nil, 400, err
		}
		if len(b) > maxRequest {
			return nil, 413, errors.New("the request is too large")
		}
		return b, 200, nil
	}
	raw, code, err := read(q.Body)
	if err != nil {
		return code, err
	}
	b := raw
	encoding := q.Header.Get("Content-Encoding")
	switch encoding {
	case "", "identity":
	case "gzip":
		z, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return 400, err
		}
		if b, code, err = read(z); err != nil {
			return code, err
		}
	default:
		return 415, errors.New("only gzip is supported")
	}
	var m collectorpb.ExportTraceServiceRequest
	if isJSON {
		if b, err = base64IDs(b); err == nil {
			err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, &m)
		}
	} else {
		err = proto.Unmarshal(b, &m)
	}
	if err != nil {
		return 400, err
	}
	if r.Forward != nil {
		r.Forward(Request{q.Header.Get("Content-Type"), encoding, raw})
	}
	r.add(m.GetResourceSpans())
	return 200, nil
}

// base64IDs changes the IDs from hex, as OTLP has them in JSON, to base64, as
// protobuf has all bytes in JSON.
func base64IDs(b []byte) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for k, e := range v {
				s, ok := e.(string)
				if !ok {
					walk(e)
					continue
				}
				switch k {
				case "traceId", "spanId", "parentSpanId", "trace_id", "span_id", "parent_span_id":
					if id, err := hex.DecodeString(s); err == nil {
						v[k] = base64.StdEncoding.EncodeToString(id)
					}
				}
			}
		}
	}
	walk(v)
	return json.Marshal(v)
}

// add converts spans and puts them into the queue.
func (r *Receiver) add(rs []*tracepb.ResourceSpans) {
	for _, res := range rs {
		attrs := res.GetResource().GetAttributes()
		name := attribute(attrs, "service.name")
		var from *Sender
		if r.Relay {
			from = newSender(attrs)
		}
		for _, sc := range res.GetScopeSpans() {
			for _, in := range sc.GetSpans() {
				if !r.admit() {
					continue
				}
				s, ok := convert(in, name, sc.GetScope().GetName())
				s.From = from
				r.mu.Lock()
				if n := s.Size(); ok && r.size+n <= maxQueue {
					r.queue = append(r.queue, s)
					r.size += n
				} else {
					r.dropped++
				}
				r.mu.Unlock()
			}
		}
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// admit counts a span against maxRate.
func (r *Receiver) admit() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.tokens = min(maxBurst, r.tokens+now.Sub(r.filled).Seconds()*maxRate)
	r.filled = now
	if r.tokens < 1 {
		r.dropped++
		return false
	}
	r.tokens--
	return true
}

// next takes a batch out of the queue.
func (r *Receiver) next() (b Batch) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b.Dropped, r.dropped = r.dropped, 0
	b.Relayed = r.Relay
	n, size := 0, 0
	for n < len(r.queue) && size < maxBatch {
		size += r.queue[n].Size()
		n++
	}
	b.Spans = r.queue[:n:n]
	r.queue = r.queue[n:]
	if r.size -= size; len(r.queue) == 0 {
		r.queue = nil
	}
	return b
}

func (r *Receiver) pass() {
	for range r.wake {
		for {
			b := r.next()
			if len(b.Spans) == 0 && b.Dropped == 0 {
				break
			}
			r.emit(b)
		}
	}
}
