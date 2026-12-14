package dockercli

import (
	"os"
	"path/filepath"
	"strings"
)

// A Link is how terminals find the command. There are two parts, and they
// are separate on purpose:
//
//   - Publish makes bacon-docker itself found. That belongs to installing it.
//   - Make puts the name docker in front of it. That is the user's choice,
//     as it takes the place of Docker's own command.
//
// Where the names are differs between the systems, see the files for each.
type Link struct {
	Command string // bacon-docker

	// For tests; the zero values are those of the user.
	Dir string // unix: where the links go, instead of ~/.local/bin
	Key string // windows: the registry key with the user's Path, instead of Environment
}

// LinkStatus is what there is of the name docker.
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
