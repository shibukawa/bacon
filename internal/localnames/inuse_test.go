package localnames

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
)

func TestInUse(t *testing.T) {
	if !Supported {
		t.Skip("no way to find the processes on this system")
	}
	me := fmt.Sprintf("(PID %d)", os.Getpid())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := listen(ln.Addr().String()); err == nil || !strings.Contains(err.Error(), me) || !strings.Contains(err.Error(), "is used by") {
		t.Errorf("a taken TCP port: %v", err)
	}
	dns, err := ServeDNS("127.0.0.1:0", netip.MustParseAddr(Loopback))
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	n := &Names{DNSAddr: dns.Addr().String(), WebAddr: "127.0.0.1:0", List: func() []Service { return nil }}
	n.mu.Lock()
	err = n.listenLocked()
	n.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "UDP port") || !strings.Contains(err.Error(), me) {
		t.Errorf("a taken UDP port: %v", err)
	}
}
