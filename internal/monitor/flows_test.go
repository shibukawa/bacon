package monitor

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/kernel"
)

func showFlows(m Moves) string {
	var b strings.Builder
	l := func(fs []Flow) (out []string) {
		for _, f := range fs {
			out = append(out, fmt.Sprintf("%.4g+%.4g:%d", f.At, f.Ms, f.Bytes))
		}
		return out
	}
	name := func(k string) string { return strings.TrimSuffix(strings.TrimPrefix(k, "shop/"), ":shop") }
	for _, h := range m.Hops {
		fmt.Fprintf(&b, "%s>%s go %v back %v\n", name(h.From), name(h.To), l(h.Go), l(h.Back))
	}
	return b.String()
}

func TestCarry(t *testing.T) {
	gw, web, db := netip.MustParseAddr(api.GatewayIP), netip.MustParseAddr("10.89.0.2"), netip.MustParseAddr("10.89.0.4")
	at := func(ms float64) int64 { return int64(ms * msec) }
	burst := func(conn uint64, out, incoming bool, peer netip.Addr, from, to float64, n int64) kernel.Burst {
		return kernel.Burst{Conn: conn, Out: out, Incoming: incoming, Peer: netip.AddrPortFrom(peer, 1), Start: at(from), End: at(to), Bytes: n}
	}
	spans := []testSpan{
		{at: "web", id: "a", kind: "server", start: 0, end: 10}, {at: "web", id: "b", parent: "a", kind: "client", start: 2, end: 9},
		{at: "api", id: "c", parent: "b", kind: "server", start: 3, end: 8}, {at: "api", id: "e", parent: "c", kind: "client", start: 4, end: 7, attrs: "server.address=db"},
	}
	webOrigin, apiOrigin := origin{"shopweb", "web", "shop"}, origin{"shopapi", "api", "shop"}
	for name, c := range map[string]struct {
		web, api []kernel.Burst
		want     string
	}{
		"clear": {
			web: []kernel.Burst{
				burst(1, false, true, gw, -.5, -.4, 200), burst(1, true, true, gw, 9.5, 9.8, 5000), // from outside, seen only here
				burst(2, true, false, web, 2.1, 2.2, 300), // to api: that tells where the request arrived
			},
			api: []kernel.Burst{
				burst(7, false, true, web, 2.5, 2.6, 300), burst(7, true, true, web, 4, 6, 100_000), burst(7, true, true, web, 7, 7.5, 50),
				burst(7, false, true, web, 20, 20.1, 300), // the next request
				burst(9, true, false, db, 4.1, 4.1, 100), burst(9, false, false, db, 4.5, 6.5, 1_000_000),
			},
			want: "outside>web go [-0.5+0.1:200] back [9.5+0.3:5000]\n" +
				"web>api go [2.5+0.1:300] back [4+2:100000 7+0.5:50]\n" +
				"api>db go [4.1+0:100] back [4.5+2:1000000]\n",
		},
		"two connections to db": {
			api: []kernel.Burst{
				burst(9, true, false, db, 4.1, 4.1, 100), burst(9, false, false, db, 4.5, 6.5, 1_000_000),
				burst(10, true, false, db, 5, 5, 100), // of another request
			},
			want: "outside>web go [] back []\nweb>api go [] back []\napi>db go [] back []\n",
		},
		"HTTP/2": {
			api:  []kernel.Burst{func() kernel.Burst { b := burst(9, true, false, db, 4.1, 4.1, 100); b.Shared = true; return b }()},
			want: "outside>web go [] back []\nweb>api go [] back []\napi>db go [] back []\n",
		},
		"busy before": {
			api:  []kernel.Burst{burst(9, false, false, db, 3, 4.5, 100_000)},
			want: "outside>web go [] back []\nweb>api go [] back []\napi>db go [] back []\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var f flows
			f.add(webOrigin, c.web)
			f.add(apiOrigin, c.api)
			f.arrive(apiOrigin, []kernel.Sighting{{Trace: "t", Parent: "b", Conn: 7, At: at(2.55)}, {Trace: "t", Parent: "x", At: at(2.55)}})
			m := shopTrace(spans...).byID["t"].Value.(*trace).moves(testAtlas().resolve)
			f.carry(&m, testAtlas())
			if got := showFlows(m); got != c.want {
				t.Errorf("got\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

func TestOnly(t *testing.T) {
	ms := func(ns int64) float64 { return float64(ns) / msec }
	b := func(conn uint64, out bool, from, to float64) flowed {
		return flowed{"api", kernel.Burst{Conn: conn, Out: out, Start: int64(from * msec), End: int64(to * msec), Bytes: 1}}
	}
	var f flows
	called := func(l []flowed, ms func(int64) float64, lo, hi float64) []flowed {
		return f.called(l, func(netip.Addr) bool { return true }, ms, lo, hi)
	}
	show := func(l []flowed) (out []string) {
		for _, x := range l {
			out = append(out, fmt.Sprint(x.Out, ms(x.Start)))
		}
		return out
	}
	// Commands one after the other on one connection; the answer to the
	// first ends just as the second starts.
	redis := []flowed{b(9, true, .4, .45), b(9, false, .5, .97), b(9, true, 1, 1.05), b(9, false, 1.1, 1.15), b(9, true, 1.3, 1.35)}
	if got := fmt.Sprint(show(called(redis, ms, .98, 1.2))); got != "[true 1 false 1.1]" {
		t.Errorf("second command: %s", got)
	}
	if got := called(redis, ms, .48, 1.2); got != nil {
		t.Errorf("a request began before: %v", show(got))
	}
	if got := called(append(redis, b(10, true, 1.1, 1.1)), ms, .98, 1.2); got != nil {
		t.Errorf("two connections: %v", show(got))
	}
	if got := fmt.Sprint(show(called(append(redis, b(10, true, 1.3, 1.3)), ms, .98, 1.2))); got != "[true 1 false 1.1]" {
		t.Errorf("another request after it: %s", got)
	}
}

func TestAnswered(t *testing.T) {
	var f flows
	ms := func(ns int64) float64 { return float64(ns) / msec }
	b := func(conn uint64, out bool, from, to float64, n int64) flowed {
		return flowed{"web", kernel.Burst{Conn: conn, Out: out, Incoming: true, Start: int64(from * msec), End: int64(to * msec), Bytes: n}}
	}
	show := func(l []flowed) string {
		var out []string
		for _, x := range l {
			out = append(out, fmt.Sprint(x.Out, x.Bytes))
		}
		return fmt.Sprint(out)
	}
	answered := func(l []flowed, lo, hi float64) string {
		return show(f.answered(l, func(netip.Addr) bool { return true }, ms, lo, hi))
	}
	// An upload with 100 Continue, one connection for each request; the one
	// before ended just before.
	l := []flowed{
		b(1, false, -12, -11.9, 300), b(1, false, -11.5, -11, 60000), b(1, true, -10.5, -10.5, 340),
		b(2, false, -9.4, -9.4, 274), b(2, true, -9.2, -9.2, 25), b(2, false, -9, -1, 2_000_000), b(2, true, 44.9, 45, 340),
		b(3, false, 45.5, 45.5, 150), // the next request
	}
	if got := answered(l, 0, 44.8); got != "[false 274 true 25 false 2000000 true 340]" {
		t.Errorf("upload: %s", got)
	}
	// Two that are not answered yet.
	l = append(l, b(4, false, -1, -1, 150))
	if got := answered(l, 0, 44.8); got != "[]" {
		t.Errorf("two requests: %s", got)
	}
}
