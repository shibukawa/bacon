// Package otlp receives traces that programs in a container send with the
// OpenTelemetry protocol.
package otlp

import (
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// Span is what the monitor keeps of an OpenTelemetry span. Everything in it is
// chosen by the container.
type Span struct {
	Trace   string // hex
	ID      string
	Parent  string `json:",omitempty"`
	Name    string
	Kind    string `json:",omitempty"` // server, client, producer, consumer; else empty
	Service string `json:",omitempty"` // service.name
	Scope   string `json:",omitempty"` // the library that made the span
	Start   int64  // Unix ns
	End     int64
	Error   bool    `json:",omitempty"`
	Message string  `json:",omitempty"` // of the error
	Attrs   []Attr  `json:",omitempty"`
	Events  []Event `json:",omitempty"`
	Links   []Link  `json:",omitempty"`
	Cut     bool    `json:",omitempty"` // something was left out because of the limits
	From    *Sender `json:",omitempty"` // only of relayed spans
	Used    *Used   `json:",omitempty"` // nil: not known
}

// Used is what the whole container used during a span, so other requests may
// have a part in it. Times are in ns.
type Used struct {
	CPU           int64
	File          int64 // time in file I/O
	Read, Written int64 // bytes of files
}

// Sender says where a program ran, as far as its SDK found out. Both may be
// empty.
type Sender struct{ Container, Host string }

type Attr struct{ K, V string }

type Event struct {
	At    int64 // Unix ns
	Name  string
	Attrs []Attr `json:",omitempty"`
}

// Link points to a span that this one belongs to without being its child.
type Link struct{ Trace, ID string }

// Limits for one span, so that a container cannot fill the memory of the
// server with a few of them.
const (
	maxName   = 256
	maxValue  = 4 << 10
	maxAttrs  = 64
	maxEvents = 32
	maxLinks  = 32
	maxText   = 32 << 10 // all attributes and events together
	maxDepth  = 4        // of lists in attributes
)

// Size is about how much memory the span takes.
func (s *Span) Size() int {
	n := 350 + len(s.Name) + len(s.Service) + len(s.Scope) + len(s.Message) + 100*len(s.Links)
	for _, a := range s.Attrs {
		n += 32 + len(a.K) + len(a.V)
	}
	for _, e := range s.Events {
		n += 64 + len(e.Name)
		for _, a := range e.Attrs {
			n += 32 + len(a.K) + len(a.V)
		}
	}
	return n
}

// converter makes a Span within the limits.
type converter struct {
	s    Span
	left int
}

func (c *converter) text(s string, limit int) string {
	if len(s) > limit {
		c.s.Cut = true
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		s = s[:limit]
	}
	return strings.Clone(s) // the original may keep a whole message alive
}

func (c *converter) attrs(in []*commonpb.KeyValue) (out []Attr) {
	for _, kv := range in {
		if len(out) == maxAttrs || c.left <= 0 {
			c.s.Cut = true
			break
		}
		var b strings.Builder
		writeValue(&b, kv.GetValue(), 0)
		a := Attr{c.text(kv.GetKey(), maxName), c.text(b.String(), min(maxValue, c.left))}
		c.left -= len(a.K) + len(a.V)
		out = append(out, a)
	}
	return out
}

// writeValue writes v as text; it stops soon after maxValue bytes.
func writeValue(b *strings.Builder, v *commonpb.AnyValue, depth int) {
	if b.Len() > maxValue {
		return
	}
	switch v := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		if depth > 0 {
			b.WriteString(strconv.Quote(v.StringValue[:min(len(v.StringValue), maxValue)]))
		} else {
			b.WriteString(v.StringValue)
		}
	case *commonpb.AnyValue_BoolValue:
		fmt.Fprint(b, v.BoolValue)
	case *commonpb.AnyValue_IntValue:
		fmt.Fprint(b, v.IntValue)
	case *commonpb.AnyValue_DoubleValue:
		fmt.Fprint(b, v.DoubleValue)
	case *commonpb.AnyValue_BytesValue:
		b.WriteString(hex.EncodeToString(v.BytesValue[:min(len(v.BytesValue), maxValue)]))
	case *commonpb.AnyValue_ArrayValue:
		if depth == maxDepth {
			b.WriteString("[…]")
			return
		}
		b.WriteByte('[')
		for i, e := range v.ArrayValue.GetValues() {
			if b.Len() > maxValue {
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			writeValue(b, e, depth+1)
		}
		b.WriteByte(']')
	case *commonpb.AnyValue_KvlistValue:
		if depth == maxDepth {
			b.WriteString("{…}")
			return
		}
		b.WriteByte('{')
		for i, e := range v.KvlistValue.GetValues() {
			if b.Len() > maxValue {
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(e.GetKey()[:min(len(e.GetKey()), maxValue)]) + ": ")
			writeValue(b, e.GetValue(), depth+1)
		}
		b.WriteByte('}')
	}
}

// id returns an ID in hex, or "" if it is not valid.
func id(b []byte, size int) string {
	if len(b) != size {
		return ""
	}
	for _, c := range b {
		if c != 0 {
			return hex.EncodeToString(b)
		}
	}
	return ""
}

var kinds = map[tracepb.Span_SpanKind]string{
	tracepb.Span_SPAN_KIND_SERVER: "server", tracepb.Span_SPAN_KIND_CLIENT: "client",
	tracepb.Span_SPAN_KIND_PRODUCER: "producer", tracepb.Span_SPAN_KIND_CONSUMER: "consumer",
}

// convert returns false for a span without valid IDs or times.
func convert(in *tracepb.Span, service, scope string) (Span, bool) {
	c := converter{left: maxText}
	s := &c.s
	s.Trace, s.ID, s.Parent = id(in.GetTraceId(), 16), id(in.GetSpanId(), 8), id(in.GetParentSpanId(), 8)
	if s.Trace == "" || s.ID == "" || in.GetStartTimeUnixNano() > math.MaxInt64 || in.GetEndTimeUnixNano() > math.MaxInt64 {
		return Span{}, false
	}
	s.Start = int64(in.GetStartTimeUnixNano())
	s.End = max(s.Start, int64(in.GetEndTimeUnixNano()))
	s.Name, s.Kind = c.text(in.GetName(), maxName), kinds[in.GetKind()]
	s.Service, s.Scope = c.text(service, maxName), c.text(scope, maxName)
	if st := in.GetStatus(); st.GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		s.Error, s.Message = true, c.text(st.GetMessage(), maxValue)
	}
	s.Attrs = c.attrs(in.GetAttributes())
	for _, e := range in.GetEvents() {
		if len(s.Events) == maxEvents || c.left <= 0 {
			s.Cut = true
			break
		}
		ev := Event{At: int64(min(e.GetTimeUnixNano(), math.MaxInt64)), Name: c.text(e.GetName(), maxName)}
		ev.Attrs = c.attrs(e.GetAttributes())
		c.left -= len(ev.Name)
		s.Events = append(s.Events, ev)
	}
	for _, l := range in.GetLinks() {
		if len(s.Links) == maxLinks {
			s.Cut = true
			break
		}
		if k := (Link{id(l.GetTraceId(), 16), id(l.GetSpanId(), 8)}); k.Trace != "" && k.ID != "" {
			s.Links = append(s.Links, k)
		}
	}
	return *s, true
}

// attribute returns the value of a text attribute, or "".
func attribute(attrs []*commonpb.KeyValue, key string) string {
	for _, kv := range attrs {
		if kv.GetKey() == key {
			return kv.GetValue().GetStringValue()
		}
	}
	return ""
}

func newSender(attrs []*commonpb.KeyValue) *Sender {
	var c converter
	return &Sender{c.text(attribute(attrs, "container.id"), maxName), c.text(attribute(attrs, "host.name"), maxName)}
}
