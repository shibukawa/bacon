package monitor

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/shibukawa/tct/internal/otlp"
)

// All requests of GraphQL are a POST to the same path, and their answers have
// the status 200 also with errors. What the spans of GraphQL libraries tell
// about the operation is shown at the span of the request.

// GraphQL is what a request with GraphQL does.
type GraphQL struct {
	Documents []string `json:",omitempty"`
	Errors    []string `json:",omitempty"` // in the answer
	labels    []string
}

const (
	maxOperations = 4 // of a request
	maxFields     = 3 // in the label of an operation without a name
)

func (g *GraphQL) label() string {
	if g == nil {
		return ""
	}
	if len(g.labels) > maxOperations {
		return strings.Join(g.labels[:maxOperations], ", ") + ", …"
	}
	return strings.Join(g.labels, ", ")
}

func (g *GraphQL) add(label, document string) {
	if label != "" && !slices.Contains(g.labels, label) {
		g.labels = append(g.labels, label)
	}
	if document != "" && len(g.Documents) < maxOperations && !slices.Contains(g.Documents, document) {
		g.Documents = append(g.Documents, document)
	}
}

func (g *GraphQL) fail(message string) {
	// The instrumentation of JavaScript has the errors of the answer as JSON.
	var list []struct{ Message string }
	if json.Unmarshal([]byte(message), &list) == nil && len(list) > 0 {
		for _, e := range list {
			g.failed(first(e.Message, "error"))
		}
		return
	}
	if message == "" {
		message = "error"
	}
	g.failed(message)
}

func (g *GraphQL) failed(message string) {
	if len(g.Errors) < 20 && !slices.Contains(g.Errors, message) {
		g.Errors = append(g.Errors, message)
	}
}

// ofGraphQL reports whether the span is from a library for GraphQL.
func (r *record) ofGraphQL() bool {
	scope := strings.ToLower(r.Scope)
	if strings.Contains(scope, "graphql") || strings.Contains(scope, "gqlgen") || strings.Contains(scope, "strawberry") {
		return true
	}
	return slices.ContainsFunc(r.Attrs, func(a otlp.Attr) bool {
		return strings.HasPrefix(a.K, "graphql.") || strings.HasPrefix(a.K, "gql.") || a.K == "component" && a.V == "graphql"
	})
}

// operation returns the operation that the span is about. The first names of
// the attributes are those of the semantic conventions; the others are from
// older versions, gqlgen and Strawberry.
func (r *record) operation() (label, document string) {
	if r.attr("graphql.field.name", "graphql.field.path", "graphql.path") != "" {
		return "", "" // a resolver, with a part of the document
	}
	document = r.attr("graphql.document", "graphql.source", "graphql.document.body", "graphql.query", "gql.request.query", "query")
	name := r.attr("graphql.operation.name", "graphql.operationName", "gql.request.operationName", "gql.operation.name")
	kind := strings.ToLower(r.attr("graphql.operation.type", "gql.operation.type"))
	if document != "" {
		op := parseGraphQL(document, name)
		if op.kind == "" && kind == "" && name == "" {
			return "", "" // some other "query"
		}
		kind, name = first(kind, op.kind), first(name, op.name)
		if name == "" && len(op.fields) > 0 {
			name = "{ " + strings.Join(op.fields, ", ") + " }"
		}
	}
	if kind == "" && name == "" {
		return "", document
	}
	return strings.TrimSpace(first(kind, "graphql") + " " + name), document
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// graphQL finds the operations of a trace, by the ID of the spans that stand
// for the request: that of the server, and that of the caller.
func (t *trace) graphQL(sorted []*record) map[string]*GraphQL {
	var out map[string]*GraphQL
	at := func(id string) *GraphQL {
		if out == nil {
			out = map[string]*GraphQL{}
		}
		if out[id] == nil {
			out[id] = &GraphQL{}
		}
		return out[id]
	}
	for _, r := range sorted {
		if !r.ofGraphQL() {
			continue
		}
		var on []*GraphQL
		if r.calls() { // to a service that may send no spans
			on = append(on, at(r.ID))
		} else if s := t.request(r); s != nil {
			on = append(on, at(s.ID))
			if p := t.spans[s.Parent]; p != nil && p.calls() {
				on = append(on, at(p.ID))
			}
		}
		label, document := r.operation()
		var errors []string
		for _, e := range r.Events {
			if e.Name == "exception" {
				for _, a := range e.Attrs {
					if a.K == "exception.message" {
						errors = append(errors, a.V)
					}
				}
			}
		}
		if r.Error && len(errors) == 0 {
			errors = append(errors, r.Message)
		}
		if n, _ := strconv.Atoi(r.attr("graphql.error.count", "graphql.errors.count", "gql.errors.count")); n > 0 && len(errors) == 0 {
			errors = append(errors, strconv.Itoa(n)+" errors in the answer")
		}
		for _, g := range on {
			g.add(label, document)
			for _, e := range errors {
				g.fail(e)
			}
		}
	}
	for id, g := range out {
		if len(g.labels) == 0 { // only resolvers have arrived so far
			delete(out, id)
		}
	}
	return out
}

// request returns the span with which the request came to the container, or nil
// if that was not received.
func (t *trace) request(r *record) (server *record) {
	for p, n := r, 0; p != nil && p.from == r.from && n < len(t.spans); p, n = t.spans[p.Parent], n+1 {
		if p.Kind == "server" {
			server = p
		}
	}
	return server
}

type graphQLOperation struct {
	kind, name string
	fields     []string // the first ones, if there is no name
}

// parseGraphQL returns the operation with the name, or else the first one. Its
// kind is "" if this is not GraphQL. The document may be cut off.
func parseGraphQL(s, name string) (op graphQLOperation) {
	var tok string
	next := func() string {
		tok, s = graphQLToken(s)
		return tok
	}
	for next() != "" {
		cur := graphQLOperation{kind: tok}
		switch tok {
		case "{":
			cur.kind = "query"
		case "query", "mutation", "subscription", "fragment":
			if next(); isName(tok) {
				cur.name = tok
			}
			for round := 0; tok != "" && (tok != "{" || round > 0); next() { // variables may have { }
				round += nesting(tok, "(", ")")
			}
		default:
			return op
		}
		prev := ""
		for depth, round := 1, 0; depth > 0 && next() != ""; prev = tok {
			depth += nesting(tok, "{", "}")
			round += nesting(tok, "(", ")")
			if depth != 1 || round != 0 || !isName(tok) || prev == "@" || prev == "..." || prev == "on" {
				continue
			}
			if after, _ := graphQLToken(s); after == ":" { // an alias
				continue
			}
			if len(cur.fields) < maxFields {
				cur.fields = append(cur.fields, tok)
			} else if len(cur.fields) == maxFields {
				cur.fields = append(cur.fields, "…")
			}
		}
		if cur.kind != "fragment" && (op.kind == "" || name != "" && cur.name == name) {
			op = cur
		}
	}
	return op
}

func nesting(tok, open, shut string) int {
	switch tok {
	case open:
		return 1
	case shut:
		return -1
	}
	return 0
}

func isName(tok string) bool { return tok != "" && wordByte(tok[0]) && (tok[0] < '0' || tok[0] > '9') }

func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z'
}

// graphQLToken returns the next token and what follows it.
func graphQLToken(s string) (tok, rest string) {
	for s != "" {
		if strings.IndexByte(" \t\r\n,", s[0]) >= 0 {
			s = s[1:]
		} else if strings.HasPrefix(s, "\ufeff") {
			s = s[3:]
		} else if s[0] == '#' {
			_, s, _ = strings.Cut(s, "\n")
		} else {
			break
		}
	}
	if s == "" {
		return "", ""
	}
	n := 1
	switch c := s[0]; {
	case strings.HasPrefix(s, `"""`):
		if n = strings.Index(s[3:], `"""`) + 6; n == 5 {
			n = len(s)
		}
	case c == '"':
		for n < len(s) && s[n] != '"' {
			if s[n] == '\\' {
				n++
			}
			n++
		}
		n = min(n+1, len(s))
	case strings.HasPrefix(s, "..."):
		n = 3
	default:
		for wordByte(c) && n < len(s) && wordByte(s[n]) {
			n++
		}
	}
	return s[:n], s[n:]
}
