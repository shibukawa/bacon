// Package procname lets the processes that run containers show up in Task
// Manager, Get-Process, Activity Monitor, ps and the like under the name of
// their image, such as "nginx@container.exe" ("nginx@container" outside
// Windows). Systems take that name from the executable file, so they are
// started through hard links to bacon.
//
// bacon.exe must not get a version resource with a FileDescription: Task Manager
// would show that, the same for all links, instead of the file name.
package procname

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/shibukawa/bacon/internal/image"
)

// The names end in suffix (suffix_*.go). '@' cannot occur in a repository
// name and, unlike parentheses, needs no quoting in cmd, PowerShell or a
// POSIX shell.

// Exe returns the path of this program under the name "NAME"+suffix,
// creating the link if needed below root, the image store. The name is only
// cosmetic, so if that fails it returns the path of this program itself.
func Exe(root, name string) (string, error) { return exeIn(root, name, "") }

// StableExe is Exe at a path that this version of bacon keeps:
// bin/v<version>/NAME, whatever the build. macOS ties the cameras' and the
// microphone's permission of a program outside an app to its path, so that
// a path of each build asked anew after each (a container of Android, which
// has them). There is one such container at a time: a new build replaces the
// link under the containers that still run the old one.
func StableExe(root, name, version string) (string, error) {
	return exeIn(root, name, "v"+clean(version))
}

func exeIn(root, name, dir string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := ensureExe(root, self, clean(name)+suffix, dir); err == nil {
		return p, nil
	}
	return self, nil
}

// Named reports whether this process was started through a link of Exe.
func Named() bool {
	self, err := os.Executable()
	return err == nil && strings.HasSuffix(self, suffix)
}

// ForImage returns the name for containers of an image: the last part of its
// repository, "nginx" for docker.io/library/nginx:alpine. ref is what the user
// called the image, which may be an ID; names are the names it has. Images made
// for dev containers have names like "base", so those are marked.
func ForImage(ref string, names []string) string {
	name := image.NormalizeName(ref)
	if !slices.Contains(names, name) {
		if len(names) == 0 {
			return "image"
		}
		name = names[0]
	}
	name, _, _ = strings.Cut(name, "@")
	repo, last := path.Split(name)
	last, _, _ = strings.Cut(last, ":")
	if m := devImage.FindStringSubmatch(last); m != nil {
		return DevContainer(m[1])
	}
	if strings.HasSuffix(repo, "/devcontainers/") {
		return DevContainer(last)
	}
	return last
}

// devImage matches images that the dev container tools build for a folder, to
// add features or change the user's ID.
var devImage = regexp.MustCompile(`^vsc-(.+)-[0-9a-f]{64}(-features)?(-uid)?$`)

// DevContainer marks the name of a container that an editor works in.
func DevContainer(name string) string {
	const prefix = "devcontainer--"
	return prefix + strings.TrimPrefix(name, prefix)
}

// clean makes name safe as the start of a file name.
func clean(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}, name)
	if name == "" {
		return "image"
	}
	return name[:min(len(name), 64)]
}

// ensureExe returns a path to self's content under the given file name. It is
// a hard link, or a copy if self is on another volume. Links live in a
// directory per build of bacon, so replacing bacon.exe does not leave containers
// running an old build.
func ensureExe(root, self, name, stable string) (string, error) {
	fi, err := os.Stat(self)
	if err != nil {
		return "", err
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d", strings.ToLower(self), fi.Size(), fi.ModTime().UnixNano()))
	bin := filepath.Join(root, "bin")
	dir := filepath.Join(bin, hex.EncodeToString(key[:6]))
	if stable != "" {
		dir = filepath.Join(bin, stable)
	}
	p := filepath.Join(dir, name)
	usable := func() bool {
		l, err := os.Stat(p)
		return err == nil && (os.SameFile(fi, l) || l.Size() == fi.Size() && l.ModTime().Equal(fi.ModTime()))
	}
	if usable() {
		return p, nil
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o755); err == nil {
		if stable == "" {
			removeOthers(bin, dir)
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	os.Remove(p)
	if err := os.Link(self, p); err == nil || usable() {
		return p, nil
	}
	if err := copyExe(self, p, fi); err != nil && !usable() {
		return "", err
	}
	return p, nil
}

func copyExe(src, dst string, fi fs.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), "copy-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, in)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chtimes(tmp.Name(), fi.ModTime(), fi.ModTime()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// removeOthers deletes the links of other builds. Those still running cannot
// be deleted and stay until the next new build.
func removeOthers(bin, keep string) {
	dirs, _ := os.ReadDir(bin)
	for _, d := range dirs {
		dir := filepath.Join(bin, d.Name())
		if dir == keep || !d.IsDir() || strings.HasPrefix(d.Name(), "v") { // StableExe's stay
			continue
		}
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			os.Remove(filepath.Join(dir, f.Name()))
		}
		os.Remove(dir)
	}
}
