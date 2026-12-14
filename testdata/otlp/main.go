// Command otlp sends a span to each default address of OpenTelemetry, as a
// program in a container. With "listen" it listens on one of them itself. With
// "collect" it is a collector, which has the ports of the receiver itself and
// passes a span on, and then a web server on port 80 and gRPC on port 81.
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
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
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

func collect() {
	own := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "own") })
	for _, port := range []string{":4318", ":80"} {
		ln, err := net.Listen("tcp", port)
		if err != nil {
			fmt.Println(err)
			return
		}
		go http.Serve(ln, own)
	}
	ln, err := net.Listen("tcp", ":81")
	if err != nil {
		fmt.Println(err)
		return
	}
	g := grpc.NewServer()
	healthpb.RegisterHealthServer(g, health.NewServer())
	go g.Serve(ln)
	m := request("passedon")
	m.ResourceSpans[0].Resource = &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
		{Key: "host.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "elsewhere"}}},
	}}
	b, _ := proto.Marshal(m)
	res, err := http.Post("http://otel.bacon.internal:4318/v1/traces", "application/x-protobuf", bytes.NewReader(b))
	if err != nil {
		fmt.Println(err)
		return
	}
	body, _ := io.ReadAll(res.Body)
	fmt.Printf("relay %d %q\n", res.StatusCode, body)
	select {}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "collect" {
		collect()
		return
	}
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
