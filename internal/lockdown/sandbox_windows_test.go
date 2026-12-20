package lockdown

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestPrepare starts a copy of the test process as that of a container and
// checks which files and processes it reaches.
func TestPrepare(t *testing.T) {
	t.Setenv("BACON_LOCKDOWN", "")
	root := t.TempDir()
	mine, other := filepath.Join(root, "containers", "mine"), filepath.Join(root, "containers", "other")
	if err := GrantDir(other); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"layers/l", "containers/mine/f", "containers/other/f", "settings.json", "home"} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPrepareChild$", "-test.v")
	cmd.Env = append(os.Environ(), "PREPARE_TEST="+root)
	done, err := Prepare(cmd, Process{Root: root, Write: []string{mine}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	done()
	t.Logf("%s", out)
	if err != nil || !strings.Contains(string(out), "--- PASS") {
		t.Fatalf("%v", err)
	}
	// A layer that the process wrote gets the access list of its new place.
	moved := filepath.Join(root, "layers", "moved")
	if err := os.Rename(filepath.Join(mine, "layer"), moved); err != nil {
		t.Fatal(err)
	}
	if err := Inherit(moved); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		kind uint32
		what string
		want bool
	}{{sidStore, root, true}, {sidDir, mine, false}} {
		sid, err := ownSID(x.kind, x.what)
		if err != nil {
			t.Fatal(err)
		}
		if got := listed(t, moved, sid); got != x.want {
			t.Errorf("entry of %v in the moved layer: %v, want %v", sid, got, x.want)
		}
	}
}

func listed(t *testing.T, path string, sid *windows.SID) (found bool) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	aces(acl, func(_ uint32, _ *windows.ACCESS_ALLOWED_ACE, s *windows.SID) { found = found || s.Equals(sid) })
	return found
}

func TestPrepareChild(t *testing.T) {
	root := os.Getenv("PREPARE_TEST")
	if root == "" {
		t.Skip("run by TestPrepare")
	}
	if !Confined() {
		t.Fatal("not confined")
	}
	if StubSID() == nil {
		t.Error("no SID for stubs")
	}
	home, _ := os.UserHomeDir()
	may := func(what string, want bool, err error) {
		t.Helper()
		if (err == nil) != want {
			t.Errorf("%s: %v, want it to work: %v", what, err, want)
		}
	}
	read := func(p string) error { _, err := os.ReadFile(p); return err }
	write := func(p string) error { return os.WriteFile(p, []byte("y"), 0o644) }
	list := func(p string) error { _, err := os.ReadDir(p); return err }
	may("read a layer", true, read(filepath.Join(root, "layers", "l")))
	may("write a layer", false, write(filepath.Join(root, "layers", "l")))
	may("add a layer", false, write(filepath.Join(root, "layers", "new")))
	may("read its own file", true, read(filepath.Join(root, "containers", "mine", "f")))
	may("write its own file", true, write(filepath.Join(root, "containers", "mine", "f")))
	may("write a layer of its own", true, write(filepath.Join(root, "containers", "mine", "layer")))
	may("make a directory of its own", true, os.MkdirAll(filepath.Join(root, "containers", "mine", "a", "b"), 0o755))
	may("read another container's file", false, read(filepath.Join(root, "containers", "other", "f")))
	may("write another container's file", false, write(filepath.Join(root, "containers", "other", "f")))
	may("list the containers", false, list(filepath.Join(root, "containers")))
	may("read the settings", false, read(filepath.Join(root, "settings.json")))
	may("write into the store", false, write(filepath.Join(root, "new")))
	may("list the user's folder", false, list(home))
	may("write into the user's folder", false, write(filepath.Join(home, "bacon-lockdown-test")))
	may("write into C:\\", false, os.Mkdir(os.Getenv("SystemDrive")+`\bacon-lockdown-test`, 0o755))
	may("read a system file", true, read(filepath.Join(os.Getenv("SystemRoot"), `System32\drivers\etc\hosts`)))

	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(os.Getppid()))
	if err == nil {
		windows.CloseHandle(h)
	}
	may("open the server's process", false, err)
}
