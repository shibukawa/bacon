//go:build darwin && arm64

// Package machtest builds the stub process for tests.
package machtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

var (
	once sync.Once
	path string
	err  error
)

// Stub returns the path of a stub (tools/darwin/bacon-stub.c) built with
// the system's C compiler, once per test binary. It skips the test if
// there is no compiler.
func Stub(t testing.TB) string {
	t.Helper()
	once.Do(func() {
		_, file, _, _ := runtime.Caller(0)
		root := filepath.Join(filepath.Dir(file), "..", "..", "..")
		src := filepath.Join(root, "tools", "darwin", "bacon-stub.c")
		ent := filepath.Join(root, "tools", "darwin", "stub.entitlements")
		dir, e := os.MkdirTemp("", "bacon-stub")
		if e != nil {
			err = e
			return
		}
		path = filepath.Join(dir, "bacon-stub")
		out, e := exec.Command("cc", "-O2", "-Wl,-platform_version,macos,11.0,12.0", "-o", path, src).CombinedOutput()
		if e != nil {
			err = &buildError{string(out), e}
			return
		}
		if out, e := exec.Command("codesign", "-f", "-s", "-", "--entitlements", ent, path).CombinedOutput(); e != nil {
			err = &buildError{string(out), e}
		}
	})
	if err != nil {
		t.Skip("cannot build the stub:", err)
	}
	return path
}

type buildError struct {
	out string
	err error
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.out }
