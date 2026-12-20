// Package progdir tells where bacon is installed, so that it finds what is
// installed beside it (lib/ and libexec/ beside bin/, the stub), also in the
// processes of containers.
package progdir

import (
	"os"
	"path/filepath"
	"strings"
)

// programDirEnv tells the processes that bacon starts where bacon is: they run
// links to it elsewhere (procname.Exe), without the files that are beside it.
const programDirEnv = "BACON_PROGRAM_DIR"

func init() {
	if dir, link := exeDir(); dir != "" && !link {
		os.Setenv(programDirEnv, dir)
	}
}

// Dir returns the directory that bacon was installed in: that of its
// executable, through links.
func Dir() string {
	if d := os.Getenv(programDirEnv); d != "" {
		return d
	}
	dir, _ := exeDir()
	return dir
}

// exeDir returns the directory of this program and whether it is a link of
// procname.Exe.
func exeDir() (dir string, link bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	// Through /usr/local/bin/bacon, say, to where bacon is.
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Dir(exe), strings.HasSuffix(strings.TrimSuffix(exe, ".exe"), "@container")
}
