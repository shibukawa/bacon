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
	key := fmt.Sprintf(`Software\bacon-test-%d`, os.Getpid())
	defer registry.DeleteKey(registry.CURRENT_USER, key)
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	os.MkdirAll(other, 0o755)
	before := `%USERPROFILE%\bin;C:\Some Dir\tools;;` + other
	k.SetExpandStringValue("Path", before)
	k.Close()
	set := func(v string, plain bool) {
		k, _ := registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
		defer k.Close()
		if plain {
			k.SetStringValue("Path", v)
		} else {
			k.SetExpandStringValue("Path", v)
		}
	}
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
	name := filepath.Join(dir, "docker.exe")
	l := &Link{Command: cmd, Key: key}
	if st := l.Status(); st.Made || st.OnPath || st.First != "" || st.Path != name {
		t.Errorf("before: %+v", st)
	}

	// Installing: bacon-docker is found, and nothing is called docker.
	for range 2 { // twice is the same as once
		if err := l.Publish(); err != nil {
			t.Fatal(err)
		}
		if v, typ := value(); v != dir+";"+before || typ != registry.EXPAND_SZ {
			t.Errorf("Path %q (type %d), want the directory and %q", v, typ, before)
		}
	}
	if st := l.Status(); st.Made || !st.OnPath {
		t.Errorf("published: %+v", st)
	}
	if _, err := os.Stat(name); err == nil {
		t.Error("installing made the name docker")
	}

	// The name: on and off change nothing but the link.
	for range 2 {
		if err := l.Make(); err != nil {
			t.Fatal(err)
		}
	}
	if st := l.Status(); !st.Made || !st.OnPath || st.First != "" {
		t.Errorf("made: %+v", st)
	}
	if b, _ := os.ReadFile(name); string(b) != "program" {
		t.Error("the link is not the program")
	}
	if v, _ := value(); v != dir+";"+before {
		t.Errorf("the name changed Path: %q", v)
	}

	// A docker of somebody else that a terminal finds first.
	os.WriteFile(filepath.Join(other, "docker.cmd"), []byte("@echo other"), 0o755)
	set(other+";"+strings.ToUpper(dir)+`\`, false)
	if st := l.Status(); !st.Made || !st.OnPath || st.First != filepath.Join(other, "docker.cmd") {
		t.Errorf("behind another: %+v", st)
	}
	set(dir+";"+before, false)

	for range 2 {
		if err := l.Remove(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(name); err == nil {
		t.Error("the link is still there")
	}
	if _, err := os.Stat(cmd); err != nil {
		t.Error("the program went with the name")
	}
	if v, _ := value(); v != dir+";"+before {
		t.Errorf("removing the name changed Path: %q", v)
	}

	// Uninstalling: Path is what it was, to the letter.
	for range 2 {
		if err := l.Unpublish(); err != nil {
			t.Fatal(err)
		}
		if v, _ := value(); v != before {
			t.Errorf("Path after uninstalling: %q, want what it was", v)
		}
	}

	// The entry goes however it was written; a directory that is on Path
	// already is not added again.
	set(other+";"+strings.ToUpper(dir)+`\`, false)
	if err := l.Publish(); err != nil {
		t.Fatal(err)
	}
	if v, _ := value(); v != other+";"+strings.ToUpper(dir)+`\` {
		t.Errorf("Path with the directory in it was changed: %q", v)
	}
	l.Unpublish()
	if v, _ := value(); v != other {
		t.Errorf("Path after removing: %q", v)
	}

	// A Path that is plain text stays plain text; a missing one is made.
	set(`C:\plain`, true)
	l.Publish()
	if v, typ := value(); v != dir+`;C:\plain` || typ != registry.SZ {
		t.Errorf("plain Path %q (type %d)", v, typ)
	}
	l.Unpublish()
	k, _ = registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	k.DeleteValue("Path")
	k.Close()
	if err := l.Publish(); err != nil {
		t.Fatal(err)
	}
	if v, _ := value(); v != dir {
		t.Errorf("new Path %q", v)
	}
	l.Unpublish()
}

func TestSameDir(t *testing.T) {
	os.Setenv("BACON_TEST_DIR", `C:\Users\me`)
	for _, c := range []struct {
		entry, dir string
		same       bool
	}{
		{`C:\Users\me\.bacon\docker-cli`, `C:\Users\me\.bacon\docker-cli`, true},
		{`c:\users\ME\.bacon\docker-cli\`, `C:\Users\me\.bacon\docker-cli`, true},
		{`"C:\Users\me\.bacon\docker-cli"`, `C:\Users\me\.bacon\docker-cli`, true},
		{`%BACON_TEST_DIR%\.bacon\docker-cli`, `C:\Users\me\.bacon\docker-cli`, true},
		{`C:\Users\me\.bacon\docker-cli2`, `C:\Users\me\.bacon\docker-cli`, false},
		{`C:\Users\me\.bacon`, `C:\Users\me\.bacon\docker-cli`, false},
		{``, `C:\Users\me\.bacon\docker-cli`, false},
	} {
		if sameDir(c.entry, c.dir) != c.same {
			t.Errorf("%q and %q: %v", c.entry, c.dir, !c.same)
		}
	}
}
