package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Metadata of bind-mounted files. The tree holds what the container sees;
// these carry the changes to the host file too, so that host programs and
// the next start of the container see them:
//
//   - chmod: the permission bits, but the owner (the user running bacon)
//     keeps read and write, and search on a directory, which bacon needs to
//     serve the file. Set-user-ID, set-group-ID and sticky stay in the tree.
//     What the container sees of host files when it reads them anew is still
//     the mode of the mount (FS.HostPerm).
//   - utimensat: the access and modification times.
//   - chown is not carried: the users of the container are not those of the
//     host, and an unprivileged bacon could not give a file away anyway. The
//     owner stays in the tree, as before.
//
// They are best effort: a host that refuses (a file of another user, a file
// system without modes) leaves the change in the tree only, as it was before.

// SetHostMode gives the host file of n the permission bits of mode.
func (n *Inode) SetHostMode(mode uint32) {
	if n.Host == "" || n.IsSymlink() || n.ReadOnly() {
		return
	}
	keep := uint32(0o600)
	if n.IsDir() {
		keep = 0o700
	}
	chmodHost(n.Host, mode&0o777|keep)
}

// SetHostTimes sets the access and modification times of the host file of n
// (of a symbolic link itself).
func (n *Inode) SetHostTimes(atime, mtime time.Time) {
	if n.Host == "" || n.ReadOnly() {
		return
	}
	if utimesHost(n.Host, atime, mtime, n.IsSymlink()) != nil {
		return
	}
	// Note the new state, or hostSync would take it for a change by another
	// program.
	if h, ok := n.Data.(*HostData); ok {
		if fi, err := os.Lstat(n.Host); err == nil {
			h.mu.Lock()
			n.host = stateOf(fi)
			h.mu.Unlock()
		}
	}
}

// Symlink makes name in directory n a symbolic link to target. In a bind
// mount the link is made on the host too, unless the host cannot (Windows):
// then it is only in the tree, and gone when the container starts again.
func (n *Inode) Symlink(name, target string, uid, gid uint32) (*Inode, error) {
	if !n.IsDir() {
		return nil, ENOTDIR
	}
	defer lockHost(n)()
	if n.GenDir != nil || n.Gen != nil {
		return nil, EACCES
	}
	if n.Child(name) != nil {
		return nil, EEXIST
	}
	if n.ReadOnly() {
		return nil, EROFS
	}
	c := NewInode(n.FS, S_IFLNK|0o777)
	c.Target, c.UID, c.GID = target, uid, gid
	if n.Host != "" {
		p := filepath.Join(n.Host, name)
		switch err := symlinkHost(target, p); {
		case err == nil:
			c.Host = p
		case !errors.Is(err, errors.ErrUnsupported):
			return nil, hostErr(err)
		}
	}
	n.SetChild(name, c)
	return c, nil
}

// createHostSpecial makes the FIFO c at path on the host (Create). It
// reports false where the host cannot have one, and c stays in the tree.
func createHostSpecial(c *Inode, path string, mode uint32) (bool, error) {
	if c.Mode&S_IFMT != S_IFIFO {
		return false, nil // sockets and devices only make sense in the container
	}
	switch err := mkfifoHost(path, mode&0o777|0o600); {
	case err == nil:
		return true, nil
	case errors.Is(err, errors.ErrUnsupported):
		return false, nil
	default:
		return false, hostErr(err)
	}
}
