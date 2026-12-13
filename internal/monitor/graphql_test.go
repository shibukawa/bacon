package monitor

import (
	"strings"
	"testing"

	"github.com/shibukawa/tct/internal/otlp"
)

func TestParseGraphQL(t *testing.T) {
	for doc, want := range map[string]string{
		`query GetUser($id: ID! = "}", $f: F = {a: 1}) @cached(ttl: 3) { user(id: $id) { name } }`: "query GetUser",
		"# query No { a }\nmutation  Add{a}": "mutation Add",
		`{ me { id } first: posts(x: {y: 1}) @include(if: $a) { id } ...F ... on User { zzz } a, b, c }`: "query  me posts a …",
		`query($a: Int) { b }`:                     "query  b",
		`fragment F on U { x } query A { a }`:      "query A",
		`query A { a } subscription B { b }`:       "subscription B", // the name is asked for
		"query Cut($a: Int) { a(b: \"not termin":   "query Cut",
		`{ a(s: """ } "quoted" """) b(s: "\"}") }`: "query  a b",
		"":                         "",
		"SELECT * FROM x":          "",
		"query":                    "query",
		"}":                        "",
		"\ufeffquery X{a}":         "query X",
		"query Q { query { x } }":  "query Q",
		strings.Repeat("{", 10000): "query",
	} {
		op := parseGraphQL(doc, "B")
		if got := strings.TrimSpace(strings.Join(append([]string{op.kind, op.name}, func() []string {
			if op.name != "" {
				return nil
			}
			return op.fields
		}()...), " ")); got != want {
			t.Errorf("%.60s: %q, want %q", doc, got, want)
		}
	}
}

func FuzzParseGraphQL(f *testing.F) {
	f.Add(`query A($a: [Int!] = "x") { a: b(c: """d""") @e { ...F } }`)
	f.Fuzz(func(t *testing.T, s string) { parseGraphQL(s, "A") })
}

func TestGraphQLTrace(t *testing.T) {
	web, api := origin{"1", "web", ""}, origin{"2", "api", ""}
	with := func(s otlp.Span, kind, scope string, attrs ...string) otlp.Span {
		s.Kind, s.Scope = kind, scope
		for i := 0; i < len(attrs); i += 2 {
			s.Attrs = append(s.Attrs, otlp.Attr{K: attrs[i], V: attrs[i+1]})
		}
		return s
	}
	s := newTraces()
	s.add(web, otlp.Batch{Spans: []otlp.Span{with(sp("t", "call", "", 0, 10), "client", "http")}})
	execute := with(sp("t", "execute", "server", 2, 8), "", "@opentelemetry/instrumentation-graphql", "graphql.source", "query GetUser { user { name } }", "graphql.operation.name", "GetUser", "graphql.operation.type", "query")
	resolve := with(sp("t", "resolve", "execute", 3, 4), "", "@opentelemetry/instrumentation-graphql", "graphql.field.name", "name")
	resolve.Error, resolve.Message = true, `[{"message":"no such user"}]`
	resolve.Attrs = append(resolve.Attrs, otlp.Attr{K: "graphql.source", V: "query { field }"}) // of that name
	db := with(sp("t", "db", "resolve", 3, 4), "client", "pg")
	db.Error, db.Message = true, "not of GraphQL"
	s.add(api, otlp.Batch{Spans: []otlp.Span{with(sp("t", "server", "call", 1, 9), "server", "http", "http.response.status_code", "200"), execute, resolve, db}})
	sum, spans := s.get("t")
	if sum.Name != "query GetUser" || sum.Errors != 4 {
		t.Errorf("%+v", sum)
	}
	for _, v := range spans {
		on := v.ID == "server" || v.ID == "call"
		if (v.Label == "query GetUser") != on || (v.GraphQL != nil) != on {
			t.Errorf("%+v", v)
		}
		if on && (len(v.GraphQL.Errors) != 1 || v.GraphQL.Errors[0] != "no such user" || !v.Error || len(v.GraphQL.Documents) != 1) {
			t.Errorf("%+v", v.GraphQL)
		}
	}
	for _, q := range []string{"getuser", "op call"} {
		if l := s.list(traceFilter{text: q, limit: 1}); l.Found != 1 {
			t.Errorf("%q is not found", q)
		}
	}

	// Several operations in a request, and one sent to a service without spans.
	s.add(api, otlp.Batch{Spans: []otlp.Span{
		with(sp("b", "server", "", 0, 9), "server", "http"),
		with(sp("b", "1", "server", 1, 2), "server", "strawberry", "component", "graphql", "query", "{ a }"),
		with(sp("b", "2", "server", 3, 4), "server", "strawberry", "component", "graphql", "query", "mutation M { a }"),
		with(sp("c", "x", "", 0, 9), "client", "http", "graphql.document", "subscription S { a }"),
		with(sp("d", "x", "", 0, 9), "server", "http", "query", "{ a }"), // not GraphQL
	}})
	for id, want := range map[string]string{"b": "query { a }, mutation M", "c": "subscription S", "d": "op x"} {
		if sum, _ := s.get(id); sum.Name != want {
			t.Errorf("%s: %q, want %q", id, sum.Name, want)
		}
	}
}
