// Package brewpath finds paths of Homebrew that outlive an upgrade.
package brewpath

import (
	"os"
	"path/filepath"
	"strings"
)

// Stable returns the path through Homebrew's link to the installed version,
// PREFIX/opt/NAME/…, for one in the directory of a single version,
// PREFIX/Cellar/NAME/VERSION/…, which brew upgrade removes. What keeps the
// path of a program (a service, a link) needs the former. Other paths, and
// those whose link leads elsewhere, are returned as they are.
func Stable(p string) string {
	const cellar = "/Cellar/"
	s := filepath.ToSlash(p)
	i := strings.LastIndex(s, cellar)
	if i < 0 {
		return p
	}
	parts := strings.SplitN(s[i+len(cellar):], "/", 3) // NAME, VERSION, the rest
	if len(parts) < 3 {
		return p
	}
	opt := filepath.FromSlash(s[:i] + "/opt/" + parts[0] + "/" + parts[2])
	a, err := os.Stat(p)
	if err != nil {
		return p
	}
	if b, err := os.Stat(opt); err != nil || !os.SameFile(a, b) {
		return p
	}
	return opt
}
