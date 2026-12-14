package dockercli

import (
	"os"
	"path/filepath"
	"strings"
)

// A Link is the command named docker that leads to bacon-docker. Where it is
// and how a terminal finds it differs between the systems, see Make.
type Link struct {
	Command string // bacon-docker

	// For tests; the zero values are those of the user.
	Dir string // unix: where the link goes, instead of ~/.local/bin
	Key string // windows: the registry key with the user's Path, instead of Environment
}

// LinkStatus is what there is of the link.
type LinkStatus struct {
	Made   bool   // the link is there and leads to the command
	Path   string // where the link is, or would be
	OnPath bool   // a new terminal looks into the directory of the link
	// First is the docker that a new terminal runs, if it is another one
	// than the link.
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
