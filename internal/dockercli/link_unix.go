//go:build !windows

package dockercli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// On Linux and macOS the link is a symbolic link in ~/.local/bin, which most
// systems have on PATH for the programs of the user. tct does not change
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

// Make puts the link into the directory. A docker that is there and is not
// the link stays, and Make fails.
func (l *Link) Make() error {
	dir, err := l.dir()
	if err != nil {
		return err
	}
	p := filepath.Join(dir, "docker")
	if sameFile(p, l.Command) {
		return nil
	}
	if fi, err := os.Lstat(p); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s is another docker command, which tct does not replace", p)
		}
		if to, _ := os.Readlink(p); filepath.Base(to) != filepath.Base(l.Command) {
			return fmt.Errorf("%s is a link to %s, which tct does not replace", p, to)
		}
		os.Remove(p) // ours, to a place that is gone
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.Symlink(l.Command, p)
}

// Remove deletes the link if it is one to bacon-docker.
func (l *Link) Remove() error {
	dir, err := l.dir()
	if err != nil {
		return err
	}
	p := filepath.Join(dir, "docker")
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if to, _ := os.Readlink(p); fi.Mode()&os.ModeSymlink == 0 || filepath.Base(to) != filepath.Base(l.Command) {
		return nil // not ours
	}
	return os.Remove(p)
}
