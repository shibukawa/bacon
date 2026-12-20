package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Bind mounts on the host. What the host's file system cannot express is
// kept next to the files, in the way that others already do, so that the
// mode, the owner, symbolic links and FIFOs outlive the container:
//
//   - Windows: in the extended attributes and reparse points of WSL
//     (the "metadata" of its drvfs).
//   - Linux and macOS: in the extended attribute user.containers.override_stat
//     of Podman, with the permissions also on the file itself. Symbolic links
//     and FIFOs are real ones.
//
// A file without them appears with FS.HostPerm and belongs to root. Devices
// and sockets exist only in the container.
//
// The host's own paths are only used through a hostRoot: a guest must not get
// out of the mount with a link, or a name that means something to the host.

// hostMeta is the stored mode and owner of a host file.
type hostMeta struct {
	mode, uid, gid          uint32
	hasMode, hasUID, hasGID bool
}

// hostEntry is a host file as the container sees it.
type hostEntry struct {
	path   string
	name   string // in the container
	kind   uint32 // S_IFMT
	state  hostState
	target string // of a symbolic link
	meta   hostMeta
	fi     os.FileInfo // only from stat
}

// node makes the inode for e.
func (fs *FS) node(e *hostEntry) *Inode {
	perm := uint32(0o755)
	if fs.HostPerm != 0 {
		perm = fs.HostPerm
	}
	if e.kind == S_IFLNK {
		perm = 0o777
	}
	n := NewInode(fs, e.kind|perm)
	switch e.kind {
	case S_IFLNK:
		n.Target = e.target
	case S_IFDIR:
		n.loaded = false
	case S_IFREG:
		n.Data = &HostData{Path: e.path, size: e.state.size, root: fs.host}
		n.host = e.state
	}
	n.Host = e.path
	n.Mtime, n.Atime, n.Ctime = e.state.mtime, e.state.mtime, e.state.mtime
	n.setHostMeta(e.meta)
	return n
}

// setHostMeta takes over what is stored at the host file.
func (n *Inode) setHostMeta(m hostMeta) {
	// WSL stores only what was set: after a chmod there is no owner.
	n.hostMeta = m.hasMode && m.hasUID && m.hasGID
	if m.hasMode {
		n.Mode = n.Mode&S_IFMT | m.mode&0o7777
		n.hostMode = true
	}
	if m.hasUID {
		n.UID = m.uid
	}
	if m.hasGID {
		n.GID = m.gid
	}
}

// ChangeMeta runs change, which changes the mode or owner of n, and stores
// them if n is a file of the host. An error means that they will be lost
// with the container.
func (n *Inode) ChangeMeta(change func()) error {
	if n.Host == "" {
		change()
		return nil
	}
	defer lockHost(n)()
	was := n.meta()
	change()
	if n.gone || n.hostMeta && n.meta() == was {
		return nil // what the host has already (chown -R of a tree)
	}
	n.hostMode = true
	return n.storeMeta(nil)
}

// storeMeta stores the mode and owner of n at its host file, which may be
// open for writing as f.
func (n *Inode) storeMeta(f *os.File) error {
	err := n.FS.host.setMeta(n.Host, f, n.meta())
	n.hostMeta = err == nil
	return err
}

func (n *Inode) meta() hostMeta { return hostMeta{n.Mode, n.UID, n.GID, true, true, true} }

// SetTimes sets when n was used and changed last, also on the host.
func (n *Inode) SetTimes(atime, mtime time.Time) {
	if n.Host != "" {
		defer lockHost(n)()
	}
	n.Atime, n.Mtime, n.Ctime = atime, mtime, time.Now()
	if n.Host == "" || n.gone {
		return
	}
	if h, ok := n.Data.(*HostData); ok {
		if st, err := h.setTimes(atime, mtime); err == nil {
			n.host = st // not a change by somebody else
		}
		return
	}
	n.FS.host.setTimes(n.Host, n.Mode&S_IFMT, atime, mtime)
}

// setTimes sets the times of the file. The host must not change them again
// when it closes the file that it was written through.
func (h *HostData) setTimes(atime, mtime time.Time) (hostState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.f != nil && h.writable && fixFileTimes(h.f, atime, mtime) {
		h.fixed.Store(true)
	} else if h.unlinked {
		return hostState{}, EIO
	} else if err := h.root.setTimes(h.Path, S_IFREG, atime, mtime); err != nil {
		return hostState{}, err
	}
	var fi os.FileInfo
	var err error
	if h.f != nil {
		fi, err = h.f.Stat()
	} else {
		fi, err = h.root.lstat(h.Path)
	}
	if err != nil {
		return hostState{}, err
	}
	return stateOf(fi), nil
}

// Symlink makes a symbolic link in directory n.
func (n *Inode) Symlink(name, target string, uid, gid uint32) (*Inode, error) {
	return n.create(name, S_IFLNK|0o777, uid, gid, target)
}

// makeHost creates the host file of the new node c, called name in n. Kinds
// of files that the host does not have stay in memory.
func (n *Inode) makeHost(c *Inode, name string) error {
	p := filepath.Join(n.Host, hostName(name))
	r := n.FS.host
	var err error
	switch c.Mode & S_IFMT {
	case S_IFREG:
		f, err := r.open(p, os.O_RDWR|os.O_CREATE|os.O_EXCL)
		if err != nil {
			if os.IsExist(err) {
				// Another container or a host program made it since the
				// directory was read; the host watcher may not have told
				// yet. Take it in, so that an open without O_EXCL finds it
				// when it tries again.
				if e, serr := r.stat(p); serr == nil {
					n.SetChild(name, n.FS.node(e))
				}
			}
			return hostErr(err)
		}
		c.Host, c.hostMode = p, true
		c.storeMeta(f)
		d := newHostData(f, p)
		d.root = r
		c.Data = d
		return nil
	case S_IFDIR:
		err = r.mkdir(p)
	case S_IFLNK:
		err = r.symlink(c.Target, p)
	case S_IFIFO:
		err = r.mkfifo(p)
	default:
		return nil
	}
	if err != nil {
		if !c.IsDir() && !os.IsExist(err) && !os.IsNotExist(err) && !os.IsPermission(err) {
			return nil
		}
		return hostErr(err)
	}
	c.Host, c.hostMode = p, true
	c.storeMeta(nil)
	return nil
}

// Exchange swaps two entries, which both exist.
func Exchange(a *Inode, aName string, b *Inode, bName string) error {
	defer lockHost(a, b)()
	x, y := a.Child(aName), b.Child(bName)
	if x == nil || y == nil {
		return ENOENT
	}
	if a.ReadOnly() || b.ReadOnly() {
		return EROFS
	}
	if a.FS != b.FS {
		return EXDEV
	}
	if x == y {
		return nil
	}
	if a.Host != "" {
		// In three steps: not every host can do it in one.
		px, py := filepath.Join(a.Host, hostName(aName)), filepath.Join(b.Host, hostName(bName))
		tmp := px + ".bacon-exchange"
		if err := moveHost(x, tmp); err != nil {
			return hostErr(err)
		}
		if err := moveHost(y, px); err != nil {
			moveHost(x, px)
			return hostErr(err)
		}
		if err := moveHost(x, py); err != nil {
			moveHost(y, py)
			moveHost(x, px)
			return hostErr(err)
		}
	}
	a.RemoveChild(aName)
	b.RemoveChild(bName)
	a.SetChild(aName, y)
	b.SetChild(bName, x)
	return nil
}

// settle gives c, a file without a name so far (O_TMPFILE), the name in the
// host directory n.
func (n *Inode) settle(name string, c *Inode) error {
	old := c.Contents()
	if err := n.makeHost(c, name); err != nil {
		return err
	}
	w, ok := c.Data.(WritableData)
	if !ok || old == nil {
		return nil
	}
	buf := make([]byte, 256<<10)
	for off := int64(0); ; {
		k, err := old.ReadAt(buf, off)
		if _, werr := w.WriteAt(buf[:k], off); werr != nil {
			return hostErr(werr)
		}
		off += int64(k)
		if err != nil || k == 0 {
			return nil
		}
	}
}

var errNoReparse = errors.New("not a file that Linux made")
