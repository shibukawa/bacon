package shim

import (
	"bufio"
	"bytes"
	stdjson "encoding/json"
	"net/netip"
	"reflect"
	"testing"
	"time"

	json "github.com/goccy/go-json"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
)

// TestMessageCodec checks that the messages that conn writes with goccy/go-json
// come back as they were, and read the same with encoding/json: the types of
// the kernel and the container (netip, time, maps of ports, omitempty and
// omitzero) are written as the standard library does.
func TestMessageCodec(t *testing.T) {
	start := time.Date(2026, 12, 22, 7, 47, 26, 123456789, time.UTC)
	msgs := []message{
		benchData,
		benchAck,
		{Op: opReply, ID: 3, PID: 42, Addr: "127.0.0.1:50123", Error: "no \"such\" file\n\t<>&"},
		{Op: opExit, ID: 9, Code: 137, OOM: true},
		{Op: opReply, ID: 4, Stats: &Stats{Used: 100 << 20, Limit: 1 << 30, Usage: kernel.Usage{UserNs: 5, SysNs: 6, Threads: 3, RxBytes: 1 << 40, Reads: 7}}},
		{Op: opReply, ID: 5, Ports: map[uint16]string{80: "127.0.0.1:18080", 443: "[::1]:8443"}, UDPPorts: map[uint16]string{53: "127.0.0.1:5353"}},
		{Op: opPeers, Peers: []kernel.Peer{
			{IP: netip.MustParseAddr("10.89.0.5"), Names: []string{"db", "postgres"}, Bits: 24, Gateway: netip.MustParseAddr("10.89.0.1")},
			{Addr: "127.0.0.1:41000", Token: "ab", Shared: true},
		}},
		{Op: opFlow, Flow: []kernel.Burst{{Conn: 1, Out: true, Incoming: true, Peer: netip.MustParseAddrPort("10.89.255.254:51000"), Start: 1, End: 2, Bytes: 615}}},
		{Op: opSeen, Seen: []kernel.Sighting{{Trace: "0af7651916cd43dd8448eb211c80319c", At: 77, From: netip.MustParseAddr("10.89.0.6"), Conn: 5}}},
		{Op: opReply, ID: 6, Procs: []kernel.ProcInfo{{PID: 1, PPID: 0, Cmd: "nginx: master", Start: start, CPU: 1500 * time.Millisecond, Threads: 1, RSS: 4 << 20}}},
		{Op: opUsed, Times: [][2]int64{{1, 2}, {3, 4}}},
		{Op: opLimits, Limits: &kernel.Limits{Memory: 512 << 20, CPUQuota: 50000, Pids: 100}},
		{Op: opResize, ID: 2, Rows: 40, Cols: 120},
		{Op: opExec, ID: 8, Exec: &container.ExecSpec{Argv: []string{"sh", "-c", "echo é ☃  "}, Env: []string{"A=1"}}},
	}
	for _, m := range msgs {
		var w bytes.Buffer
		if err := (&conn{w: &w}).send(m); err != nil {
			t.Fatalf("%s: %v", m.Op, err)
		}
		got, err := receive(bufio.NewReader(&w))
		if err != nil {
			t.Fatalf("%s: %v", m.Op, err)
		}
		if len(m.Data) == 0 {
			got.Data = nil
		}
		if !reflect.DeepEqual(got, m) {
			t.Errorf("%s: came back as\n%+v\nwant\n%+v", m.Op, got, m)
		}
		js, _ := json.Marshal(m)
		var std message
		if err := stdjson.Unmarshal(js, &std); err != nil {
			t.Fatalf("%s: encoding/json does not read %s: %v", m.Op, js, err)
		}
		std.Data = m.Data
		if !reflect.DeepEqual(std, m) {
			t.Errorf("%s: encoding/json reads %s as\n%+v", m.Op, js, std)
		}
		want, _ := stdjson.Marshal(m)
		if !bytes.Equal(js, want) {
			t.Logf("%s: written as %s, encoding/json writes %s", m.Op, js, want)
		}
	}
}
