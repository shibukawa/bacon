package monitor

import (
	"slices"
	"strconv"
	"strings"
)

// A span is work at a place. The map shows how a request moves from place to
// place, which follows from the spans and their parents.

// Moves is the way of a request through the services. Times are in ms since
// the start of the trace.
type Moves struct {
	*Summary
	Visits []Visit
	Hops   []Hop
	New    bool `json:",omitempty"` // the page did not ask since it came
	Cut    bool `json:",omitempty"` // there are too many to show all

	start int64 // Unix ns
}

// Visit is the time that a request spends at a place, waiting included.
type Visit struct {
	Node       string // key of a MapNode
	Span       string // ID
	Name       string
	Start, End float64
	Error      bool `json:",omitempty"`
}

// Hop is a request from one place to another and its answer.
type Hop struct {
	From, To   string
	By         int     // visit that waits for the answer, or -1
	Visit      int     // at To
	Sent, Done float64 // Done is when the answer is back; -1: there is none
	Orphan     bool    `json:",omitempty"` // From is not known, as the parent was not received

	// What went through the connection for the request and for the answer,
	// if that is known.
	Go, Back []Flow `json:",omitempty"`

	parent string // ID of the span that the request names as its parent
}

const maxVisits = 400

// peer is the other side of a call as the caller names it.
type peer struct {
	addr   string
	port   int
	system string // "postgresql", "kafka"
}

// resolver finds the place of a peer, as seen from a place; "" if it is not
// known or the caller itself.
type resolver func(from string, p peer) string

const outsideKey = "outside:" // and the project; where requests come from

func (r *record) attr(keys ...string) string {
	for _, k := range keys {
		for _, a := range r.Attrs {
			if a.K == k && a.V != "" {
				return a.V
			}
		}
	}
	return ""
}

// peer reads the attributes of the semantic conventions, also of older ones.
func (r *record) peer() peer {
	p := peer{
		addr:   r.attr("server.address", "net.peer.name", "network.peer.address", "net.peer.ip", "peer.service"),
		system: r.attr("db.system.name", "db.system", "messaging.system"),
	}
	p.port, _ = strconv.Atoi(r.attr("server.port", "net.peer.port", "network.peer.port"))
	return p
}

// calls reports whether a span of this kind is about another place.
func (r *record) calls() bool { return r.Kind == "client" || r.Kind == "producer" }

// moves returns the way of the request. resolve finds the places that sent no
// spans themselves.
func (t *trace) moves(resolve resolver) Moves {
	rs, _ := arrange(t.spans)
	start, _ := t.span()
	at := func(ns int64) float64 { return float64(ns-start) / msec }
	m := Moves{Summary: t.summary(), Visits: []Visit{}, Hops: []Hop{}, start: start}

	// visit has the visit that a span is part of.
	visit := make(map[string]int, len(rs))
	parent := func(r *record) *record { // nil also for the one that starts a circle
		p := t.spans[r.Parent]
		if p == nil {
			return nil
		}
		if _, ok := visit[p.ID]; !ok {
			return nil
		}
		return p
	}
	// enter adds a visit and the hop to it, which comes from the visit of p.
	enter := func(v Visit, from string, p *record, sent, done float64, orphan bool, parent string) int {
		m.Visits = append(m.Visits, v)
		i := len(m.Visits) - 1
		if from != "" {
			h := Hop{From: from, To: v.Node, By: -1, Visit: i, Sent: sent, Done: done, Orphan: orphan, parent: parent}
			if p != nil && done >= 0 {
				h.By = visit[p.ID]
			}
			m.Hops = append(m.Hops, h)
		}
		return i
	}

	// A call is answered by a span of the other side, if that sends any. If
	// not, the call itself tells where it went. The innermost one counts:
	// libraries wrap each other. inner has the spans with such a call below.
	inner := map[string]bool{}
	for _, r := range slices.Backward(rs) {
		p := t.spans[r.Parent]
		if p == nil {
			continue
		}
		if p.from.key() != r.from.key() {
			inner[p.ID] = inner[p.ID] || r.Kind != "consumer"
		} else if r.calls() || inner[r.ID] {
			inner[p.ID] = true
		}
	}

	queue := map[string]string{} // where a producer sent to
	for _, r := range rs {
		if len(m.Visits) >= maxVisits {
			m.Cut = true
			break
		}
		node, p := r.from.key(), parent(r)
		v := Visit{Node: node, Span: r.ID, Name: r.Name, Start: at(r.Start), End: at(r.End), Error: r.Error}
		switch {
		case r.Kind == "consumer":
			q := p
			for _, l := range r.Links {
				if q == nil && l.Trace == t.id {
					q = t.spans[l.ID]
				}
			}
			from := resolve(node, r.peer())
			if from == "" && q != nil {
				if from = queue[q.ID]; from == "" && q.from.key() != node {
					from = q.from.key()
				}
			}
			visit[r.ID] = enter(v, from, nil, v.Start, -1, false, "")
		case p != nil && p.from.key() == node:
			visit[r.ID] = visit[p.ID]
		case p != nil:
			sent, done := v.Start, v.End
			if p.calls() {
				sent = min(sent, at(p.Start))
				// Clocks of two processes differ a little. If the caller is
				// done much earlier, it did not wait.
				if done = max(done, at(p.End)); v.End-at(p.End) > 1 {
					done = -1
				}
			}
			visit[r.ID] = enter(v, p.from.key(), p, sent, done, false, r.Parent)
		case r.Kind == "server" && r.attr(untracedAttr) != "":
			// bacon saw the request: it knows the sender.
			from := resolve(node, peer{addr: r.attr("client.address")})
			if !inside(from) {
				from = outsideKey + r.from.Project
			}
			// Its connection is known by the ID of the span, see untraced.
			visit[r.ID] = enter(v, from, nil, v.Start, v.End, false, r.ID)
		case r.Kind == "server":
			visit[r.ID] = enter(v, outsideKey+r.from.Project, nil, v.Start, v.End, r.Parent != "", r.Parent)
		default:
			visit[r.ID] = enter(v, "", nil, 0, 0, false, "")
		}
		if r.calls() && !inner[r.ID] {
			if to := resolve(node, r.peer()); to != "" {
				v.Node = to
				enter(v, node, r, v.Start, v.End, false, "")
				if r.Kind == "producer" {
					queue[r.ID] = to
				}
			}
		}
	}
	return m
}

// road is a call that was seen.
type road struct{ from, to string }

func (m *Moves) roads() (out []road) {
	for _, h := range m.Hops {
		if r := (road{h.From, h.To}); !h.Orphan && r.from != r.to && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// shape chooses the building for an image or the name of a system.
func shape(name string) string {
	name = strings.ToLower(name)
	for _, s := range []struct{ shape, words string }{
		{"db", "postgres mysql mariadb mongo mssql sqlserver sql-server cockroach cassandra clickhouse elasticsearch opensearch oracle dynamodb influxdb neo4j couchdb minio timescale sqlite"},
		{"cache", "redis valkey memcached dragonfly keydb"},
		{"queue", "rabbitmq kafka nats activemq pulsar redpanda mosquitto aws_sqs"},
		{"gate", "nginx traefik haproxy envoy caddy httpd kong"},
	} {
		for w := range strings.FieldsSeq(s.words) {
			if strings.Contains(name, w) {
				return s.shape
			}
		}
	}
	return "app"
}
