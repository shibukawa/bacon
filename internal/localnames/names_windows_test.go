package localnames

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadRule(t *testing.T) {
	// Whatever rules this machine has, there is none for this domain, and
	// reading needs no administrator.
	r, err := ReadRule("no-such-domain.bacon-test.invalid")
	if err != nil || len(r.Servers) != 0 {
		t.Errorf("%+v, %v", r, err)
	}
}

func TestScript(t *testing.T) {
	in, un := script(true), script(false)
	if !strings.Contains(in, "Add-DnsClientNrptRule -Namespace '.bacon.local' -NameServers '127.0.0.2'") || strings.Contains(un, "Add-") {
		t.Errorf("install: %s\nuninstall: %s", in, un)
	}
	for _, s := range []string{in, un} {
		if !strings.Contains(s, "Remove-DnsClientNrptRule") || strings.Count(s, "\n") != 1 {
			t.Errorf("script %q", s)
		}
	}
	// How the commands reach PowerShell and how their end comes back.
	if err := powershell("$ErrorActionPreference = 'Stop'; try { exit 0 } catch { exit 1 }\n"); err != nil {
		t.Error(err)
	}
	err := powershell("$ErrorActionPreference = 'Stop'; try { throw 'it said no' } catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }\n")
	if err == nil || err.Error() != "it said no" {
		t.Errorf("a failed command: %v", err)
	}
}

func TestRun(t *testing.T) {
	// The same call as for an administrator, without asking for one.
	cmd := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	if code, err := run("open", cmd, []string{"/c", "exit 3"}); err != nil || code != 3 {
		t.Errorf("exit code %d, %v", code, err)
	}
	if code, err := run("open", cmd, []string{"/c", "exit 0"}); err != nil || code != 0 {
		t.Errorf("exit code %d, %v", code, err)
	}
	if _, err := run("open", filepath.Join(t.TempDir(), "nothing.exe"), nil); err == nil {
		t.Error("a program that does not exist ran")
	}
}

func TestNames(t *testing.T) {
	var rule Rule
	var asked []string
	var saved []bool
	refuse := error(nil)
	resolves := true
	n := &Names{
		List: func() []Service { return nil }, DNSAddr: "127.0.0.1:0", WebAddr: "127.0.0.1:0",
		Rule:     func() (Rule, error) { return rule, nil },
		Resolves: func() bool { return resolves },
		Save:     func(on bool) error { saved = append(saved, on); return nil },
		Admin: func(args ...string) error {
			asked = append(asked, strings.Join(args, " "))
			if refuse != nil {
				return refuse
			}
			rule.Servers = nil
			if args[1] == "install" {
				rule.Servers = []string{Loopback}
			}
			return nil
		},
	}
	defer n.Close()
	state := func(want, detail string) {
		t.Helper()
		n.mu.Lock()
		n.checked = time.Time{}
		n.mu.Unlock()
		if s := n.Status(); s.State != want || !strings.Contains(s.Detail, detail) {
			t.Errorf("status %+v, want %s with %q", s, want, detail)
		}
	}
	ctx := context.Background()
	state("off", "")

	// The user says no: nothing stays.
	refuse = ErrRefused
	if err := n.Set(ctx, true); !errors.Is(err, ErrRefused) {
		t.Error("a refused change:", err)
	}
	state("off", "")
	if n.dns != nil || len(saved) != 0 {
		t.Error("the servers listen after a refusal")
	}

	refuse = nil
	if err := n.Set(ctx, true); err != nil {
		t.Fatal(err)
	}
	state("on", "http://NAME.bacon.local/")
	if n.dns == nil {
		t.Fatal("no servers")
	}
	conn, err := net.Dial("tcp", n.web.Addr().String())
	if err != nil {
		t.Error("the router does not listen:", err)
	} else {
		conn.Close()
	}
	// Turning on what is on asks nobody.
	if err := n.Set(ctx, true); err != nil || len(asked) != 2 {
		t.Error(err, asked)
	}

	resolves = false
	state("error", "does not find the names")
	rule.Policy = true
	state("error", "Group Policy")
	resolves, rule.Policy = true, false
	rule.Servers = []string{"127.0.0.1"}
	state("error", "to 127.0.0.1 and not to 127.0.0.2")
	rule.Servers = nil
	state("error", "bacon names install")
	rule.Servers = []string{Loopback}

	// Turning off needs the administrator too; without, it stays on.
	refuse = errors.New("it failed with exit code 1")
	if err := n.Set(ctx, false); err == nil || !strings.Contains(err.Error(), "bacon names uninstall") {
		t.Error("a failed change:", err)
	}
	state("on", "")
	refuse = nil
	if err := n.Set(ctx, false); err != nil {
		t.Fatal(err)
	}
	state("off", "")
	if n.dns != nil {
		t.Error("the servers still listen")
	}
	if want := "names install, names install, names uninstall, names uninstall"; strings.Join(asked, ", ") != want {
		t.Errorf("asked %v, want %s", asked, want)
	}
	if len(saved) != 3 || !saved[0] || !saved[1] || saved[2] {
		t.Error("saved:", saved)
	}

	// A rule that was left: no question to turn on, one to turn off.
	rule.Servers = []string{Loopback}
	state("off", "still has the rule")
	asked = nil
	if err := n.Set(ctx, true); err != nil || len(asked) != 0 {
		t.Error(err, asked)
	}
	state("on", "")

	// While Windows asks, the page says so, and the request may give up.
	block := make(chan struct{})
	n.Admin = func(...string) error { <-block; rule.Servers = nil; return nil }
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := n.Set(short, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Error("a change that takes long:", err)
	}
	state("waiting", "taskbar")
	if err := n.Set(ctx, false); err == nil || !strings.Contains(err.Error(), "still waits") {
		t.Error("a second question:", err)
	}
	close(block)
	for i := 0; i < 100 && n.Status().State == "waiting"; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	state("error", "has no rule") // the user answered after the page gave up: it is still on
	if err := n.Set(ctx, false); err != nil {
		t.Error(err)
	}
	state("off", "")

	// The port is taken.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	n.WebAddr = taken.Addr().String()
	if err := n.Set(ctx, true); err == nil || !strings.Contains(err.Error(), "cannot listen") {
		t.Error("a taken port:", err)
	}
	n.Start()
	state("error", "cannot listen")
}
