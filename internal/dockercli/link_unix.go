//go:build !windows

package dockercli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// On Linux and macOS both names are symbolic links in ~/.local/bin, which
// most systems have on PATH for the programs of the user. bacon does not change
// PATH: that is in files of the shell, which are the user's to edit.

func (l *Link) dir() (string, error) {
	if l.Dir != "" {
		return l.Dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin"), nil
}

// ours reports whether p is a symbolic link to a bacon-docker.
func (l *Link) ours(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return false
	}
	to, _ := os.Readlink(p)
	return filepath.Base(to) == filepath.Base(l.Command)
}

// link makes the name in the directory lead to the command. A program that
// is there under the name and is not such a link stays, and link fails.
func (l *Link) link(name string) error {
	dir, err := l.dir()
	if err != nil {
		return err
	}
	p := filepath.Join(dir, name)
	if sameFile(p, l.Command) {
		return nil
	}
	if _, err := os.Lstat(p); err == nil {
		if !l.ours(p) {
			return fmt.Errorf("%s is another program, which bacon does not replace", p)
		}
		os.Remove(p) // ours, to a place that is gone
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.Symlink(l.Command, p)
}

// unlink removes the name from the directory if it is a link to bacon-docker.
func (l *Link) unlink(name string) error {
	dir, err := l.dir()
	if err != nil {
		return err
	}
	p := filepath.Join(dir, name)
	if !l.ours(p) {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Publish makes terminals find bacon-docker.
func (l *Link) Publish() error { return l.link(filepath.Base(l.Command)) }

// Unpublish takes back what Publish did.
func (l *Link) Unpublish() error { return l.unlink(filepath.Base(l.Command)) }

func (l *Link) Status() LinkStatus {
	dir, err := l.dir()
	if err != nil {
		return LinkStatus{}
	}
	st := LinkStatus{Path: filepath.Join(dir, "docker")}
	st.Made = sameFile(st.Path, l.Command)
	dirs := filepath.SplitList(os.Getenv("PATH"))
	for _, d := range dirs {
		if sameFile(d, dir) {
			st.OnPath = true
		}
	}
	if first := firstIn(dirs, []string{"docker"}); first != "" && !sameFile(first, l.Command) {
		st.First = first
	}
	return st
}

// Make puts the name docker beside bacon-docker.
func (l *Link) Make() error { return l.link("docker") }

// Remove deletes the name docker if it leads to bacon-docker.
func (l *Link) Remove() error { return l.unlink("docker") }
