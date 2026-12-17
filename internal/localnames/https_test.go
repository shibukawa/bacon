package localnames

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestTrustedReadsOnly(t *testing.T) {
	if !Supported {
		t.Skip("no trust store of this system")
	}
	// An authority that was just made is not one that the system trusts.
	ca, err := newCA()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := Trusted(ca.DER); ok || err != nil {
		t.Errorf("trusted %v, %v", ok, err)
	}
	if _, err := Trusted(nil); err == nil {
		t.Error("no certificate is fine")
	}
}

func TestNamesHTTPS(t *testing.T) {
	rule := Rule{Servers: []string{ruleServer}}
	trusted := map[string]bool{}
	var asked []string
	var refuse error
	var saved []bool
	n := &Names{
		List: func() []Service { return nil }, DNSAddr: "127.0.0.1:0", WebAddr: "127.0.0.1:0", TLSAddr: "127.0.0.1:0",
		Rule: func() (Rule, error) { return rule, nil }, Resolves: func() bool { return true },
		Admin:     func(...string) error { return errors.New("nobody is asked: the rule is there") },
		Dir:       t.TempDir(),
		SaveHTTPS: func(on bool) error { saved = append(saved, on); return nil },
		Store: &TrustStore{
			Trusted: func(der []byte) (bool, error) { return trusted[string(der)], nil },
			Trust: func(der []byte) error {
				asked = append(asked, "trust")
				if refuse == nil {
					trusted[string(der)] = true
				}
				return refuse
			},
			Untrust: func(der []byte) error {
				asked = append(asked, "untrust")
				if refuse == nil {
					delete(trusted, string(der))
				}
				return refuse
			},
		},
	}
	defer n.Close()
	state := func(want, detail string) {
		t.Helper()
		if s := n.HTTPSStatus(); s.State != want || !strings.Contains(s.Detail, detail) {
			t.Errorf("status %+v, want %s with %q", s, want, detail)
		}
	}
	ctx := context.Background()
	state("off", "")
	if err := n.SetHTTPS(ctx, true); err == nil || !strings.Contains(err.Error(), "names on first") {
		t.Error("HTTPS without the names:", err)
	}
	if err := n.Set(ctx, true); err != nil {
		t.Fatal(err)
	}

	refuse = ErrDeclined
	if err := n.SetHTTPS(ctx, true); !errors.Is(err, ErrDeclined) {
		t.Error("a declined question:", err)
	}
	state("off", "")
	if n.tls != nil {
		t.Error("HTTPS listens without trust")
	}

	refuse = nil
	if err := n.SetHTTPS(ctx, true); err != nil {
		t.Fatal(err)
	}
	state("on", n.ca.File)
	if got, err := get(n.ca, n.tls.Addr().String(), "bacon.local"); err != nil || !strings.Contains(got, "No running container") {
		t.Errorf("over HTTPS: %q, %v", got, err)
	}
	if err := n.SetHTTPS(ctx, true); err != nil || len(asked) != 2 { // on already: nobody is asked
		t.Error(err, asked)
	}

	// The names go off and on: HTTPS goes with them.
	if err := n.Set(ctx, false); err == nil {
		t.Fatal("the rule was removed without the administrator")
	}
	n.Admin = func(...string) error { rule.Servers = nil; return nil }
	if err := n.Set(ctx, false); err != nil {
		t.Fatal(err)
	}
	state("error", "names are off")
	if n.tls != nil {
		t.Error("HTTPS listens without the names")
	}
	rule.Servers = []string{ruleServer}
	if err := n.Set(ctx, true); err != nil {
		t.Fatal(err)
	}
	state("on", "")
	if n.tls == nil {
		t.Fatal("HTTPS did not come back with the names")
	}

	// The user removes the authority in the system's own settings.
	der := n.ca.DER
	delete(trusted, string(der))
	state("error", "does not trust")
	trusted[string(der)] = true

	// Turning off needs the answer too; then nothing is left.
	refuse = ErrDeclined
	if err := n.SetHTTPS(ctx, false); !errors.Is(err, ErrDeclined) {
		t.Error("a declined question:", err)
	}
	state("on", "")
	refuse = nil
	file := n.ca.File
	if err := n.SetHTTPS(ctx, false); err != nil {
		t.Fatal(err)
	}
	state("off", "")
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) || n.tls != nil || trusted[string(der)] {
		t.Error("something of the authority is left:", err)
	}
	if want := "trust, trust, untrust, untrust"; strings.Join(asked, ", ") != want {
		t.Errorf("asked %v, want %s", asked, want)
	}
	if len(saved) != 3 || !saved[0] || !saved[1] || saved[2] {
		t.Error("saved:", saved)
	}

	// The next bacon serve: on, but the files are gone.
	n.StartHTTPS()
	state("error", "is gone")
}
