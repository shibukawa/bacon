package localnames

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReadDelegate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.dns-delegate")
	if r, err := readDelegate(path, Domain); err != nil || len(r.Servers) != 0 {
		t.Error("no file:", r, err)
	}
	for in, want := range map[string][]string{
		"[Delegate]\nDNS=127.0.0.1:15353\nDomains=~bacon.local\n":                  {ruleServer},
		"# DNS=1.1.1.1\n[Delegate]\nDNS = 1.2.3.4 5.6.7.8\nDomains=a ~bacon.local": {"1.2.3.4", "5.6.7.8"},
		"[Delegate]\nDNS=127.0.0.1:15353\nDomains=~other.local\n":                  nil,
	} {
		if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		if r, err := readDelegate(path, Domain); err != nil || !slices.Equal(r.Servers, want) {
			t.Errorf("%q: %v %v, want %v", in, r, err, want)
		}
	}
}

// TestResolved looks names up with a systemd-resolved of its own. It runs in
// namespaces made by testdata/resolved.sh, as root.
func TestResolved(t *testing.T) {
	if os.Getenv("BACON_TEST_RESOLVED") == "" {
		t.Skip("run testdata/resolved.sh as root")
	}
	path := filepath.Join(delegateDir, delegateFile)
	if err := writeDelegate(path); err != nil {
		t.Fatal(err)
	}
	if r, err := ReadRule(Domain); err != nil || !r.ours() {
		t.Fatal(r, err)
	}
	resolved := exec.Command("/usr/lib/systemd/systemd-resolved")
	resolved.Stderr = os.Stderr
	if err := resolved.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		resolved.Process.Kill()
		resolved.Wait()
	}()
	n := &Names{List: func() []Service { return nil }, Dir: t.TempDir()}
	defer n.Close()
	n.Start()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		s := n.Status()
		if s.State == "on" {
			t.Log(s.Detail)
			break
		}
		if time.Now().After(end) {
			t.Fatal(s)
		}
	}
	out, err := exec.Command("getent", "ahostsv4", "web.shop."+Domain).CombinedOutput()
	t.Logf("%s", out)
	if err != nil || !strings.HasPrefix(string(out), Loopback) {
		t.Error("getent:", err)
	}
	if out, err := exec.Command("getent", "hosts", "web.other.local").CombinedOutput(); err == nil {
		t.Errorf("a name of another domain was found: %s", out)
	}
	res, err := http.Get("http://nothing." + Domain + portOf(n.web, 80) + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Error(res.Status)
	}
}

func TestAsksResolved(t *testing.T) {
	for _, c := range []struct {
		resolv, nsswitch string
		want             bool
	}{
		{"# x\nnameserver 127.0.0.53\noptions edns0\n", "", true},
		{"nameserver 10.255.255.254\n", "hosts: files dns\n", false},
		{"nameserver 10.0.0.1\n", "passwd: files\nhosts: files myhostname resolve [!UNAVAIL=return] dns\n", true},
		{"", "", false},
	} {
		if got := asksResolved(c.resolv, c.nsswitch); got != c.want {
			t.Errorf("%q %q: %v", c.resolv, c.nsswitch, got)
		}
	}
	if v := systemdVersion("systemd 259 (259.5-0ubuntu3)\n+PAM"); v != 259 {
		t.Error(v)
	}
}
