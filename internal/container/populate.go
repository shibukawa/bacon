package container

import (
	"io"
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// populate copies what directory n of the image holds into the empty host
// directory host, as Docker fills a new volume: directories, files and
// symbolic links, with their permission bits. Owners stay the host user's
// (files of volumes belong to root in the container anyway). Devices,
// FIFOs and sockets are left out. A symbolic link that the host cannot
// make (Windows without the privilege) is left out too.
func populate(n *vfs.Inode, host string) error {
	for _, name := range n.Names() {
		c := n.Child(name)
		if c == nil {
			continue
		}
		p := filepath.Join(host, name)
		perm := os.FileMode(c.Mode & 0o777)
		switch c.Mode & linux.S_IFMT {
		case linux.S_IFDIR:
			if err := os.Mkdir(p, perm|0o700); err != nil {
				return err
			}
			if err := populate(c, p); err != nil {
				return err
			}
		case linux.S_IFREG:
			if err := copyData(c, p, perm); err != nil {
				return err
			}
		case linux.S_IFLNK:
			os.Symlink(c.Target, p)
		}
	}
	return nil
}

func copyData(n *vfs.Inode, p string, perm os.FileMode) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm|0o600)
	if err != nil {
		return err
	}
	if n.Data != nil {
		if _, err := io.Copy(f, io.NewSectionReader(n.Data, 0, n.Size())); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}
