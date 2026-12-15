package localnames

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// tempResolver points the files of the domains to a temporary directory and
// leaves the cache of the system alone.
func tempResolver(t *testing.T) string {
	t.Helper()
	dir, flush := resolverDir, flushCommands
	resolverDir, flushCommands = filepath.Join(t.TempDir(), "resolver"), "true"
	t.Cleanup(func() { resolverDir, flushCommands = dir, flush })
	return resolverDir
}

func TestReadRuleDarwin(t *testing.T) {
	dir := tempResolver(t)
	if r, err := ReadRule(Domain); err != nil || len(r.Servers) != 0 {
		t.Errorf("no file: %+v, %v", r, err)
	}
	os.MkdirAll(dir, 0o755)
	for content, want := range map[string][]string{
		resolverContent():                                {sys.server},
		"nameserver 127.0.0.1\n":                         {"127.0.0.1:53"},
		"# nameserver 10.0.0.1\nnameserver ::1\nport 99": {"[::1]:99"},
	} {
		os.WriteFile(filepath.Join(dir, Domain), []byte(content), 0o644)
		if r, err := ReadRule(Domain); err != nil || !slices.Equal(r.Servers, want) {
			t.Errorf("%q: %+v, %v; want %v", content, r, err, want)
		}
	}
}

// The commands create and remove the file, through sh and through osascript
// as the settings page runs them, here without an administrator.
func TestScriptDarwin(t *testing.T) {
	dir := tempResolver(t)
	file := filepath.Join(dir, Domain)
	check := func(how string, install bool) {
		t.Helper()
		b, err := os.ReadFile(file)
		if install && (err != nil || string(b) != resolverContent()) {
			t.Errorf("%s: %q, %v", how, b, err)
		}
		if !install && !os.IsNotExist(err) {
			t.Errorf("%s: the file is left: %v", how, err)
		}
	}
	for _, install := range []bool{true, false} {
		if err := Register(install); err != nil {
			t.Fatal(err)
		}
		check("sh", install)
	}
	for _, install := range []bool{true, false} {
		cmd := exec.Command("/usr/bin/osascript", "-e", "do shell script "+appleScript(script(install)))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("osascript: %v: %s", err, out)
		}
		check("osascript", install)
	}
	// A failed write is a failure, although the cache is cleared after it.
	resolverDir = "/dev/null/resolver"
	if err := Register(true); err == nil {
		t.Error("writing where nothing can be written succeeded")
	}
	if s := appleScript(`a "b" \c`); s != `"a \"b\" \\c"` {
		t.Errorf("appleScript: %s", s)
	}
	if args := adminCommand("true", "why").Args; len(args) != 3 || !strings.HasSuffix(args[2], `with prompt "why" with administrator privileges`) {
		t.Errorf("admin command: %q", args)
	}
}

func TestSecurityArgs(t *testing.T) {
	if got := strings.Join(trustArgs("/k", "/f"), " "); got != "add-trusted-cert -r trustRoot -k /k /f" {
		t.Error(got)
	}
	un, del := untrustArgs("/k", "/f", []byte("x"))
	if strings.Join(un, " ") != "remove-trusted-cert /f" || strings.Join(del, " ") != "delete-certificate -Z 11F6AD8EC52A2984ABAAFD7C3B516503785C2072 /k" {
		t.Error(un, del)
	}
}

// The router listens on all addresses, as macOS lets only root listen on
// port 80 of 127.0.0.1, and lets only this machine in.
func TestLocalOnly(t *testing.T) {
	ln, err := listen(":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	accepted := make(chan net.Addr, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c.RemoteAddr()
			c.Close()
		}
	}()
	for _, host := range []string{"127.0.0.1", "::1"} {
		c, err := net.Dial("tcp", net.JoinHostPort(host, port))
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		select {
		case <-accepted:
		case <-time.After(5 * time.Second):
			t.Errorf("%s was not let in", host)
		}
	}
	var other string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			other = n.IP.String()
			break
		}
	}
	if other == "" {
		t.Skip("no address but loopback to come from")
	}
	c, err := net.Dial("tcp", net.JoinHostPort(other, port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("a connection from", other, "stays open")
	}
	select {
	case a := <-accepted:
		t.Error("let in from", a)
	default:
	}
}
