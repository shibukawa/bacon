package virgl

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/procname"
)

// A container's process runs a link to bacon in another directory, and must
// find what is beside bacon.
func TestProgramDirOfLink(t *testing.T) {
	if os.Getenv("VIRGL_TEST_PRINT_DIR") != "" {
		os.Stdout.WriteString(programDir() + "\n")
		os.Exit(0)
	}
	exe, err := procname.Exe(t.TempDir(), "image")
	if err != nil {
		t.Fatal(err)
	}
	self, _ := os.Executable()
	if exe == self {
		t.Skip("no link")
	}
	cmd := exec.Command(exe, "-test.run=TestProgramDirOfLink")
	cmd.Env = append(os.Environ(), "VIRGL_TEST_PRINT_DIR=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(filepath.Dir(self))
	nl := "\n"
	if got := string(out); got != want+nl {
		t.Errorf("%s: %q, want %q", runtime.GOOS, got, want)
	}
}
