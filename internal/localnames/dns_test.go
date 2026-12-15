package localnames

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func query(t *testing.T, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 7, RecursionDesired: true})
	b.StartQuestions()
	if err := b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatal(err)
	}
	msg, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestAnswer(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.2")
	for _, c := range []struct {
		name  string
		typ   dnsmessage.Type
		rcode dnsmessage.RCode
		want  string // address, or "" for no answer
	}{
		{"web.bacon.local.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "127.0.0.2"},
		{"bacon.local.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "127.0.0.2"},
		{"a.b.Bacon.LOCAL.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "127.0.0.2"},
		// Callers ask for both kinds of address: no error for the one that is not there.
		{"web.bacon.local.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, ""},
		{"web.bacon.local.", dnsmessage.TypeTXT, dnsmessage.RCodeSuccess, ""},
		{"_dns.resolver.arpa.", dnsmessage.TypeSVCB, dnsmessage.RCodeNameError, ""},
		{"notbacon.local.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{"bacon.local.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{"local.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
	} {
		var m dnsmessage.Message
		if err := m.Unpack(answer(query(t, c.name, c.typ), Domain, ip)); err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		got := ""
		if len(m.Answers) == 1 {
			got = netip.AddrFrom4(m.Answers[0].Body.(*dnsmessage.AResource).A).String()
		}
		if m.ID != 7 || !m.Response || !m.RecursionDesired || m.RCode != c.rcode || got != c.want || len(m.Questions) != 1 || m.Questions[0].Name.String() != c.name {
			t.Errorf("%s %v: %+v", c.name, c.typ, m)
		}
	}
	q := query(t, "web.bacon.local.", dnsmessage.TypeA)
	reply := answer(q, Domain, ip)
	for _, bad := range [][]byte{nil, {1, 2, 3}, q[:12], q[:len(q)-3], reply} {
		if got := answer(bad, Domain, ip); got != nil {
			t.Errorf("an answer to %x: %x", bad, got)
		}
	}
}

func FuzzAnswer(f *testing.F) {
	f.Add([]byte{0, 7, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 3, 'w', 'e', 'b', 3, 't', 'c', 't', 5, 'l', 'o', 'c', 'a', 'l', 0, 0, 1, 0, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		if msg := answer(b, Domain, netip.MustParseAddr("127.0.0.2")); msg != nil {
			var m dnsmessage.Message
			if err := m.Unpack(msg); err != nil {
				t.Fatalf("answer to %x cannot be read: %v", b, err)
			}
		}
	})
}

func TestServeDNS(t *testing.T) {
	d, err := ServeDNS("127.0.0.1:0", netip.MustParseAddr("127.0.0.2"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", d.Addr().String())
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if ips, err := r.LookupHost(ctx, "some.container.bacon.local"); err != nil || len(ips) != 1 || ips[0] != "127.0.0.2" {
		t.Error(ips, err)
	}
	if ips, err := r.LookupHost(ctx, "example.com"); err == nil {
		t.Error("a name of others was found:", ips)
	}
}
