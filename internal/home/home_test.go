package home

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeHome points the directories of the system at a new home.
func fakeHome(t *testing.T) string {
	h := t.TempDir()
	t.Setenv("BACON_HOME", "")
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("LOCALAPPDATA", filepath.Join(h, "AppData", "Local"))
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	return h
}

func TestRoot(t *testing.T) {
	h := fakeHome(t)
	var data, cache string
	switch runtime.GOOS {
	case "windows":
		data, cache = "AppData/Local/bacon", "AppData/Local/bacon"
	case "darwin":
		data, cache = "Library/Application Support/bacon", "Library/Caches/bacon"
	default:
		data, cache = ".local/share/bacon", ".cache/bacon"
	}
	data, cache = filepath.Join(h, filepath.FromSlash(data)), filepath.Join(h, filepath.FromSlash(cache))
	if r, c := Root(), Cache(Root()); r != data || c != cache {
		t.Errorf("new: %s and %s, want %s and %s", r, c, data, cache)
	}
	if s, want := SocketDir(Root()), map[bool]string{true: cache, false: data}[runtime.GOOS == "darwin"]; s != want {
		t.Errorf("the socket is in %s, want %s", s, want)
	}
	if c := Cache(filepath.Join(h, "elsewhere")); c != filepath.Join(h, "elsewhere") {
		t.Errorf("a store elsewhere has its cache in %s", c)
	}

	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		t.Setenv("XDG_DATA_HOME", filepath.Join(h, "d"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(h, "c"))
		if r, c := Root(), Cache(Root()); r != filepath.Join(h, "d", "bacon") || c != filepath.Join(h, "c", "bacon") {
			t.Errorf("with XDG: %s and %s", r, c)
		}
		t.Setenv("XDG_DATA_HOME", "relative")
		if r := Root(); r != filepath.Join(h, ".local", "share", "bacon") {
			t.Errorf("a relative XDG_DATA_HOME is used: %s", r)
		}
	}

	// That of older versions, if it is there, all in one.
	old := filepath.Join(h, ".bacon")
	os.Mkdir(old, 0o755)
	if r, c := Root(), Cache(Root()); r != old || c != old {
		t.Errorf("old: %s and %s", r, c)
	}

	t.Setenv("BACON_HOME", filepath.Join(h, "set"))
	if r, c := Root(), Cache(Root()); r != filepath.Join(h, "set") || c != r {
		t.Errorf("BACON_HOME: %s and %s", r, c)
	}
}
