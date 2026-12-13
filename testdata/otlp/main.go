// Command otlp sends a span to each default address of OpenTelemetry, as a
// program in a container. With an argument it listens on one of them itself.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

func request(name string) *collectorpb.ExportTraceServiceRequest {
	start := time.Now()
	for time.Since(start) < 300*time.Microsecond {
	}
	return &collectorpb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
		TraceId: bytes.Repeat([]byte{1}, 16), SpanId: []byte(name), Name: name,
		StartTimeUnixNano: uint64(start.UnixNano()), EndTimeUnixNano: uint64(start.Add(time.Since(start)).UnixNano()),
	}}}}}}}
}

func main() {
	if len(os.Args) > 1 {
		ln, err := net.Listen("tcp", "127.0.0.1:4318")
		if err != nil {
			fmt.Println(err)
			return
		}
		go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "own") }))
	}
	for _, host := range []string{"localhost", "127.0.0.1", "[::1]"} {
		b, _ := proto.Marshal(request("http-req"))
		res, err := http.Post("http://"+host+":4318/v1/traces", "application/x-protobuf", bytes.NewReader(b))
		if err != nil {
			fmt.Println("http", host, err)
			continue
		}
		body, _ := io.ReadAll(res.Body)
		fmt.Printf("http %s %d %q\n", host, res.StatusCode, body)
	}
	c, err := grpc.NewClient("localhost:4317", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		fmt.Println(err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = collectorpb.NewTraceServiceClient(c).Export(ctx, request("grpc-req"))
	fmt.Println("grpc", err)
	if _, err := net.DialTimeout("tcp", "127.0.0.1:4319", time.Second); err == nil {
		fmt.Println("something listens on another port")
	}
}
