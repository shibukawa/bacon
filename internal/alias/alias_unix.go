//go:build !windows

package alias

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// On Linux and macOS the name is a symbolic link in ~/.local/bin, which most
// systems have on PATH for the programs of the user. A program started through
// a link gets the name of the link as its first argument. bacon does not
// change PATH: that is in files of the shell, which are the user's to edit.

func (n *Name) dir() (string, error) {
	if n.Dir != "" {
		return n.Dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin"), nil
}

// ours reports whether p is a symbolic link to a bacon.
func (n *Name) ours(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	to, _ := os.Readlink(p)
	return filepath.Base(to) == filepath.Base(n.Target)
}

// Make puts the name docker in front of bacon. A docker that is there and
// is not such a link stays, and Make fails.
func (n *Name) Make() error {
	dir, err := n.dir()
	if err != nil {
		return err
	}
	p := filepath.Join(dir, "docker")
	if sameFile(p, n.Target) {
		return nil
	}
	if _, err := os.Lstat(p); err == nil {
		if !n.ours(p) {
			return fmt.Errorf("%s is another program, which bacon does not replace", p)
		}
		os.Remove(p) // ours, to a place that is gone
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.Symlink(n.Target, p)
}

// Remove deletes the name docker if it leads to a bacon.
func (n *Name) Remove() error {
	dir, err := n.dir()
	if err != nil {
		return err
	}
	p := filepath.Join(dir, "docker")
	if !n.ours(p) {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (n *Name) Status() Status {
	dir, err := n.dir()
	if err != nil {
		return Status{}
	}
	st := Status{Path: filepath.Join(dir, "docker")}
	st.Made = sameFile(st.Path, n.Target)
	dirs := filepath.SplitList(os.Getenv("PATH"))
	for _, d := range dirs {
		if sameFile(d, dir) {
			st.OnPath = true
		}
	}
	if first := firstIn(dirs, []string{"docker"}); first != "" && !sameFile(first, st.Path) {
		st.First = first
	}
	return st
}

// Forward is for bacon started as docker: on these systems the name is the
// program itself, so there is nowhere to forward to.
func Forward(self string) (target string, ok bool) { return "", false }
