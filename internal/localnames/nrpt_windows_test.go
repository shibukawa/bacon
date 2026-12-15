package localnames

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
