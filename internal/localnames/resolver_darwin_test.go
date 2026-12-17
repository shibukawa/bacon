package localnames

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadResolver(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "x")
	if r, err := readResolver(file); err != nil || len(r.Servers) != 0 {
		t.Errorf("no file: %+v, %v", r, err)
	}
	os.WriteFile(file, []byte("# comment\nnameserver 127.0.0.1\nport 15353\n"), 0o644)
	if r, err := readResolver(file); err != nil || !r.ours() {
		t.Errorf("%+v, %v", r, err)
	}
	os.WriteFile(file, []byte("nameserver 192.0.2.1\nnameserver ::1\n"), 0o644)
	if r, _ := readResolver(file); !slices.Equal(r.Servers, []string{"192.0.2.1:53", "[::1]:53"}) {
		t.Errorf("%+v", r)
	}
	// Reading the real place needs no administrator.
	if _, err := ReadRule("no-such-domain.bacon-test.invalid"); err != nil {
		t.Error(err)
	}
}

func TestRunAsAdminScript(t *testing.T) {
	// The script must hand over arguments quoted; only its shape is checked
	// here, as running it asks the user.
	if !strings.Contains(adminScript, "quoted form of") || !strings.Contains(adminScript, "with administrator privileges") {
		t.Error(adminScript)
	}
}
