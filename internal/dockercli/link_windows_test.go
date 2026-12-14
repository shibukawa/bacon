package dockercli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestLink(t *testing.T) {
	// A key of its own: the test never touches the Path of the user.
	key := fmt.Sprintf(`Software\tct-test-%d`, os.Getpid())
	defer registry.DeleteKey(registry.CURRENT_USER, key)
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	os.MkdirAll(other, 0o755)
	const before = `%USERPROFILE%\bin;C:\Some Dir\tools;;`
	k.SetExpandStringValue("Path", before+other)
	k.Close()
	value := func() (string, uint32) {
		v, typ, err := readPath(registry.CURRENT_USER, key)
		if err != nil {
			t.Fatal(err)
		}
		return v, typ
	}

	dir := filepath.Join(t.TempDir(), "docker-cli")
	os.MkdirAll(dir, 0o755)
	cmd := filepath.Join(dir, "bacon-docker.exe")
	os.WriteFile(cmd, []byte("program"), 0o755)
	l := &Link{Command: cmd, Key: key}
	if st := l.Status(); st.Made || st.OnPath || st.First != "" || st.Path != filepath.Join(dir, "docker.exe") {
		t.Errorf("before: %+v", st)
	}

	for range 2 { // twice is the same as once
		if err := l.Make(); err != nil {
			t.Fatal(err)
		}
		v, typ := value()
		if want := dir + ";" + before + other; v != want || typ != registry.EXPAND_SZ {
			t.Errorf("Path %q (type %d), want %q", v, typ, want)
		}
	}
	if st := l.Status(); !st.Made || !st.OnPath || st.First != "" {
		t.Errorf("made: %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "docker.exe")); string(b) != "program" {
		t.Error("the link is not the program")
	}
	// Off again: the Path is what it was, to the letter.
	if err := l.Remove(); err != nil {
		t.Fatal(err)
	}
	if v, _ := value(); v != before+other {
		t.Errorf("Path after removing: %q, want what it was", v)
	}
	if err := l.Make(); err != nil {
		t.Fatal(err)
	}

	// A docker of somebody else that a terminal finds first.
	os.WriteFile(filepath.Join(other, "docker.cmd"), []byte("@echo other"), 0o755)
	k, _ = registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	k.SetExpandStringValue("Path", other+";"+strings.ToUpper(dir)+`\`)
	k.Close()
	if st := l.Status(); !st.Made || !st.OnPath || st.First != filepath.Join(other, "docker.cmd") {
		t.Errorf("behind another: %+v", st)
	}

	// The entry goes, however it was written; the rest stays to the letter.
	if err := l.Remove(); err != nil {
		t.Fatal(err)
	}
	if v, _ := value(); v != other {
		t.Errorf("Path after removing: %q", v)
	}
	if _, err := os.Stat(filepath.Join(dir, "docker.exe")); err == nil {
		t.Error("the link is still there")
	}
	if _, err := os.Stat(cmd); err != nil {
		t.Error("the program went with the link")
	}
	if err := l.Remove(); err != nil {
		t.Error("removing twice:", err)
	}

	// A Path that is plain text stays plain text; a missing one is made.
	k, _ = registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	k.SetStringValue("Path", `C:\plain`)
	k.Close()
	l.Make()
	if v, typ := value(); v != dir+`;C:\plain` || typ != registry.SZ {
		t.Errorf("plain Path %q (type %d)", v, typ)
	}
	l.Remove()
	k, _ = registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	k.DeleteValue("Path")
	k.Close()
	if err := l.Make(); err != nil {
		t.Fatal(err)
	}
	if v, _ := value(); v != dir {
		t.Errorf("new Path %q", v)
	}
	l.Remove()
}

func TestSameDir(t *testing.T) {
	os.Setenv("TCT_TEST_DIR", `C:\Users\me`)
	for _, c := range []struct {
		entry, dir string
		same       bool
	}{
		{`C:\Users\me\.tct\docker-cli`, `C:\Users\me\.tct\docker-cli`, true},
		{`c:\users\ME\.tct\docker-cli\`, `C:\Users\me\.tct\docker-cli`, true},
		{`"C:\Users\me\.tct\docker-cli"`, `C:\Users\me\.tct\docker-cli`, true},
		{`%TCT_TEST_DIR%\.tct\docker-cli`, `C:\Users\me\.tct\docker-cli`, true},
		{`C:\Users\me\.tct\docker-cli2`, `C:\Users\me\.tct\docker-cli`, false},
		{`C:\Users\me\.tct`, `C:\Users\me\.tct\docker-cli`, false},
		{``, `C:\Users\me\.tct\docker-cli`, false},
	} {
		if sameDir(c.entry, c.dir) != c.same {
			t.Errorf("%q and %q: %v", c.entry, c.dir, !c.same)
		}
	}
}
