// Package alias gives bacon the name docker (bacon install docker), so that
// terminals and tools that run docker run bacon, which then takes only the
// commands of docker. It takes the place of Docker's own command, so it is
// the user's choice, and bacon removes only names it made.
//
// Where the name is differs between the systems, see the files for each.
package alias

import (
	"os"
	"path/filepath"
	"strings"
)

// A Name is the name docker for the program Target.
type Name struct {
	Target string // bacon

	// For tests; the zero values are those of the user.
	Dir string // where the name goes
	Key string // windows: the registry key with the user's Path, instead of Environment
}

// Status is what there is of the name docker.
type Status struct {
	Made   bool   // the name is there and leads to Target
	Path   string // where the name is, or would be
	OnPath bool   // a new terminal looks into the directory of the name
	// First is the docker that a new terminal runs, if it is another one
	// than the name.
	First string
}

// sameFile reports whether two paths name the same file.
func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// firstIn returns the first file with one of the names in the directories.
func firstIn(dirs, names []string) string {
	for _, d := range dirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		for _, n := range names {
			p := filepath.Join(d, n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}
