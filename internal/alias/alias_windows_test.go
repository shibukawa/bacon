package alias

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestName(t *testing.T) {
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

	bacon := filepath.Join(t.TempDir(), "bacon.exe")
	os.WriteFile(bacon, []byte("program"), 0o755)
	dir := filepath.Join(t.TempDir(), "alias")
	exe := filepath.Join(dir, "docker.exe")
	n := &Name{Target: bacon, Dir: dir, Key: key}
	if st := n.Status(); st.Made || st.OnPath || st.First != "" || st.Path != exe {
		t.Errorf("before: %+v", st)
	}
	for range 2 { // twice is the same as once
		if err := n.Make(); err != nil {
			t.Fatal(err)
		}
		if v, typ := value(); v != dir+";"+before || typ != registry.EXPAND_SZ {
			t.Errorf("Path %q (type %d), want the directory and %q", v, typ, before)
		}
	}
	if st := n.Status(); !st.Made || !st.OnPath || st.First != "" {
		t.Errorf("made: %+v", st)
	}
	if b, _ := os.ReadFile(exe); string(b) != "program" {
		t.Error("docker.exe is not the launcher")
	}
	if target, ok := Forward(exe); !ok || target != bacon {
		t.Errorf("docker.exe forwards to %q, %v", target, ok)
	}
	if _, ok := Forward(bacon); ok {
		t.Error("bacon itself forwards")
	}

	// A docker of somebody else that a terminal finds first.
	os.WriteFile(filepath.Join(other, "docker.cmd"), []byte("@echo other"), 0o755)
	set(other+";"+strings.ToUpper(dir)+`\`, false)
	if st := n.Status(); !st.Made || !st.OnPath || st.First != filepath.Join(other, "docker.cmd") {
		t.Errorf("behind another: %+v", st)
	}
	set(dir+";"+before, false)

	// Removing: Path is what it was, to the letter.
	for range 2 {
		if err := n.Remove(); err != nil {
			t.Fatal(err)
		}
		if v, _ := value(); v != before {
			t.Errorf("Path after removing: %q, want what it was", v)
		}
	}
	if _, err := os.Stat(exe); err == nil {
		t.Error("docker.exe is still there")
	}
	if _, err := os.Stat(bacon); err != nil {
		t.Error("bacon went with the name")
	}

	// A Path that is plain text stays plain text; a missing one is made.
	set(`C:\plain`, true)
	n.Make()
	if v, typ := value(); v != dir+`;C:\plain` || typ != registry.SZ {
		t.Errorf("plain Path %q (type %d)", v, typ)
	}
	n.Remove()
	k, _ = registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	k.DeleteValue("Path")
	k.Close()
	if err := n.Make(); err != nil {
		t.Fatal(err)
	}
	if v, _ := value(); v != dir {
		t.Errorf("new Path %q", v)
	}
	n.Remove()
}

func TestSameDir(t *testing.T) {
	os.Setenv("BACON_TEST_DIR", `C:\Users\me`)
	for _, c := range []struct {
		entry, dir string
		same       bool
	}{
		{`C:\Users\me\AppData\Local\bacon\alias`, `C:\Users\me\AppData\Local\bacon\alias`, true},
		{`c:\users\ME\AppData\Local\bacon\alias\`, `C:\Users\me\AppData\Local\bacon\alias`, true},
		{`"C:\Users\me\AppData\Local\bacon\alias"`, `C:\Users\me\AppData\Local\bacon\alias`, true},
		{`%BACON_TEST_DIR%\AppData\Local\bacon\alias`, `C:\Users\me\AppData\Local\bacon\alias`, true},
		{`C:\Users\me\AppData\Local\bacon\alias2`, `C:\Users\me\AppData\Local\bacon\alias`, false},
		{`C:\Users\me\AppData\Local\bacon`, `C:\Users\me\AppData\Local\bacon\alias`, false},
		{``, `C:\Users\me\AppData\Local\bacon\alias`, false},
	} {
		if sameDir(c.entry, c.dir) != c.same {
			t.Errorf("%q and %q: %v", c.entry, c.dir, !c.same)
		}
	}
}
