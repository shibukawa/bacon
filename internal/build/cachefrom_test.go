package build

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

// TestCacheFrom builds on one machine with the inline cache and reuses its
// steps on another one that has only the image.
func TestCacheFrom(t *testing.T) {
	dockerfile := "FROM scratch\nCOPY a /a\nCOPY b /b\n"
	files := map[string]string{"a": "a", "b": "b", "Dockerfile": dockerfile}
	build := func(e *Engine, o Options) string {
		t.Helper()
		dir := t.TempDir()
		writeFiles(t, dir, files)
		var out bytes.Buffer
		o.ContextDir, o.Progress = dir, &out
		if _, err := e.Build(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	first := newTestEngine(t)
	build(first, Options{Tags: []string{"plain:1"}})
	build(first, Options{Tags: []string{"cached:1"}, BuildArgs: map[string]string{"BUILDKIT_INLINE_CACHE": "1"}})
	var tarball bytes.Buffer
	for _, name := range []string{"plain:1", "cached:1"} {
		im, err := first.Store.Lookup(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Store.SaveTar(&tarball, []*image.Image{im}, [][]string{{name}}); err != nil {
			t.Fatal(err)
		}
		second := newTestEngine(t)
		if _, err := second.Store.LoadTar(bytes.NewReader(tarball.Bytes())); err != nil {
			t.Fatal(err)
		}
		tarball.Reset()
		out := build(second, Options{CacheFrom: []string{name}})
		switch name {
		case "plain:1":
			if strings.Contains(out, "CACHED") || !strings.Contains(out, "WARNING: --cache-from plain:1 is not used: the image has no cache keys") {
				t.Errorf("image without cache keys:\n%s", out)
			}
		case "cached:1":
			if strings.Count(out, "CACHED") != 2 || strings.Contains(out, "WARNING") {
				t.Errorf("with the cache of the image:\n%s", out)
			}
		}
	}
	// A changed file: the first step still comes from the image.
	second := newTestEngine(t)
	im, _ := first.Store.Lookup("cached:1")
	first.Store.SaveTar(&tarball, []*image.Image{im}, [][]string{{"cached:1"}})
	second.Store.LoadTar(&tarball)
	files["b"] = "changed"
	if out := build(second, Options{CacheFrom: []string{"cached:1"}}); strings.Count(out, "CACHED") != 1 {
		t.Errorf("with a changed file:\n%s", out)
	}
	if out := build(second, Options{CacheFrom: []string{"localhost:1/missing:1"}}); !strings.Contains(out, "WARNING: --cache-from localhost:1/missing:1 is not used: cannot pull it") {
		t.Errorf("missing image:\n%s", out)
	}
}

func TestSyntaxDirective(t *testing.T) {
	e := newTestEngine(t)
	dir := t.TempDir()
	for syntax, warn := range map[string]bool{"docker/dockerfile:1": false, "docker/dockerfile:1.4": false, "docker.io/docker/dockerfile:1-labs": true} {
		writeFiles(t, dir, map[string]string{"Dockerfile": "# syntax=" + syntax + "\nFROM scratch\nCOPY Dockerfile /\n"})
		var out bytes.Buffer
		if _, err := e.Build(context.Background(), Options{ContextDir: dir, Progress: &out}); err != nil {
			t.Errorf("%s: %v", syntax, err)
		}
		if got := strings.Contains(out.String(), "without the labs features"); got != warn {
			t.Errorf("%s: warning %v:\n%s", syntax, got, out.String())
		}
	}
}
