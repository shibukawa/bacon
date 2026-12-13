package monitor

import (
	"strings"
	"testing"

	"github.com/shibukawa/tct/internal/httptap"
)

func TestTalkText(t *testing.T) {
	for data, want := range map[string]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_weather"}}`:              "tools/call get_weather",
		`{"jsonrpc":"2.0","method":"sum","params":[1,2]}`:                                             "sum",
		`[{"method":"a"},{"method":"a"},{"method":"b","params":{"name":3}}]`:                          "a, b",
		`[{"method":"a"},{"method":"b"},{"method":"c"},{"method":"d"},{"method":"e"},{"method":"f"}]`: "a, b, c, d, …",
		`{"model":"m-1","messages":[]}`:                                                               "m-1",
		`{"model":{"x":1}}`:                                                                           "",
		`nothing`:                                                                                     "",
		``:                                                                                            "",
	} {
		if got := about(data); got != want {
			t.Errorf("about %s: %q, want %q", data, got, want)
		}
	}
	for data, want := range map[string]string{
		`{"id":1,"error":{"code":-32601,"message":"no such method"}}`:              "no such method",
		`{"id":1,"error":"broken"}`:                                                "broken",
		`{"id":1,"error":{"code":1}}`:                                              "error",
		`{"id":1,"error":null,"result":1}`:                                         "",
		`{"result":{"isError":true,"content":[{"type":"text","text":"too far"}]}}`: "too far",
		`{"result":{"isError":false}}`:                                             "",
		`{"choices":[{"delta":{"content":"an \"error\""}}]}`:                       "",
		`[DONE]`: "",
	} {
		if got := failure(data); got != want {
			t.Errorf("failure %s: %q, want %q", data, got, want)
		}
	}
}

func TestTalkStore(t *testing.T) {
	const id = "cccccccccccccccc"
	by := origin{ID: id, Name: "tools"}
	s := &talkstore{}
	start := func(n uint64, at int64) {
		s.add(by, httptap.Talk{ID: n, Start: &httptap.TalkStart{At: at, Path: "/mcp"}, Entries: []httptap.Entry{{Data: `{"method":"a"}`}}})
	}
	start(1, 100)
	for i := range 3 {
		s.add(by, httptap.Talk{ID: 1, Entries: []httptap.Entry{{At: 10 + float64(i), Out: true, Data: "x"}}})
	}
	s.add(by, httptap.Talk{ID: 1, Status: 200, Type: "text/event-stream"})
	s.add(by, httptap.Talk{ID: 1, End: "done", At: 30})
	s.add(by, httptap.Talk{ID: 9, End: "done"}) // not known
	x := s.byID[fileKey(id, 1)]
	if len(s.talks) != 1 || x.Label != "a" || x.First != 10 || x.Ms != 30 || x.Answers != 3 || x.Status != 200 || x.End != "done" || len(x.entries) != 4 {
		t.Fatalf("%+v", x)
	}

	start(2, 200)
	s.expire(func(string) (int64, bool) { return 150, true })
	if len(s.talks) != 1 || s.byID[fileKey(id, 1)] != nil {
		t.Errorf("%d talks", len(s.talks))
	}

	// One that does not end has limits, and so have all together.
	big := strings.Repeat("y", 1<<20)
	for range 20 {
		s.add(by, httptap.Talk{ID: 2, Entries: []httptap.Entry{{Out: true, Data: big}}})
	}
	if x := s.byID[fileKey(id, 2)]; x.held > oneTalk || x.Dropped != 5 || x.Answers != 20 {
		t.Errorf("%d bytes, %d dropped, %d answers", x.held, x.Dropped, x.Answers)
	}
	for n := uint64(3); n < 10; n++ {
		start(n, 300)
		for range 15 {
			s.add(by, httptap.Talk{ID: n, Entries: []httptap.Entry{{Out: true, Data: big}}})
		}
	}
	sum := 0
	for _, x := range s.talks {
		sum += x.held
	}
	if s.bytes > talkBytes || s.bytes != sum || len(s.talks) != len(s.byID) || len(s.talks) != 4 {
		t.Errorf("%d bytes, %d in %d talks", s.bytes, sum, len(s.talks))
	}
	s.expire(func(string) (int64, bool) { return 0, false })
	if len(s.talks) != 0 || s.bytes != 0 {
		t.Errorf("%d talks, %d bytes", len(s.talks), s.bytes)
	}
}
