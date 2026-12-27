//go:build linux && (amd64 || arm64)

package virgl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindServer(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib", "x86_64-linux-gnu", "libvirglrenderer.so.1")
	server := filepath.Join(dir, "libexec", "virgl_render_server")
	for _, p := range []string{lib, server} {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, nil, 0o755)
	}
	t.Setenv("RENDER_SERVER_EXEC_PATH", "")
	if p, err := findServer(lib); err != nil || p != server {
		t.Errorf("beside the library: %q %v", p, err)
	}
	t.Setenv("RENDER_SERVER_EXEC_PATH", filepath.Join(dir, "none"))
	if _, err := findServer(lib); err == nil {
		t.Error("a missing RENDER_SERVER_EXEC_PATH")
	}
	t.Setenv("BACON_VIRGL_LIB", filepath.Join(dir, "none.so"))
	if _, err := findLib(); err == nil || !strings.Contains(err.Error(), "BACON_VIRGL_LIB") {
		t.Errorf("a missing BACON_VIRGL_LIB: %v", err)
	}
	t.Setenv("BACON_VIRGL_LIB", "")
	t.Setenv("LD_LIBRARY_PATH", filepath.Dir(lib))
	if p, err := findLib(); err != nil || p != lib {
		t.Errorf("in LD_LIBRARY_PATH: %q %v", p, err)
	}
}
