package kernel

import (
	"io"
	"io/fs"
	"sync"

	"github.com/shibukawa/bacon/internal/androidfs"
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Read-only ext4 and EROFS on loop devices: what mount -t ext4 or -t erofs
// of /dev/block/loopN gives, read with package androidfs (which reads
// Android's images when bacon makes them). Android 15 and later's apexd
// activates APEXes only so: a loop device on each APEX's payload, mounted
// at /apex/NAME@VERSION. The tree is made at mount; file contents are read
// when they are.

// blockFS is the root of the file system on the block device src.
func (t *Thread) blockFS(src string) (*vfs.Inode, error) {
	n, err := t.lookupAt(AT_FDCWD, src, true, 0)
	if err != nil {
		return nil, err
	}
	if n.Mode&S_IFMT != S_IFBLK {
		return nil, ENOTBLK
	}
	k := t.P.k
	major, minor := vfs.DevMajorMinor(n.Rdev)
	if major != loopMajor || !k.Privileged || !k.loopExists(minor) {
		k.Unsupported("mount of block device " + src)
		return nil, ENXIO
	}
	d := &k.loops.devs[minor]
	d.mu.Lock()
	f, off := d.file, d.offset
	var size int64
	if f != nil {
		size = d.size()
		f.IncRef() // the mount reads it
	}
	d.mu.Unlock()
	if f == nil {
		return nil, ENXIO
	}
	if f.Inode == nil || f.Inode.Data == nil {
		f.DecRef()
		k.Unsupported("mount of a loop device on " + f.Path)
		return nil, EINVAL
	}
	afs, err := androidfs.Open(io.NewSectionReader(f.Inode.Data, off, size))
	if err != nil {
		f.DecRef()
		return nil, EINVAL // no ext4 nor EROFS there
	}
	root, err := blockTree(afs)
	if err != nil {
		f.DecRef()
		return nil, EIO
	}
	return root, nil
}

// blockTree is the tree of afs, read-only.
func blockTree(afs androidfs.FS) (*vfs.Inode, error) {
	an, err := afs.Root()
	if err != nil {
		return nil, err
	}
	vfsys := vfs.NewFS("")
	root := vfs.NewDir(vfsys, 0o755)
	vfsys.Root = root
	setMeta(root, an)
	links := map[uint64]*vfs.Inode{} // hard links: one inode
	var walk func(dir *vfs.Inode, an *androidfs.Node) error
	walk = func(dir *vfs.Inode, an *androidfs.Node) error {
		entries, err := afs.ReadDir(an)
		if err != nil {
			return err
		}
		for _, e := range entries {
			c := e.Node
			if !c.Mode.IsDir() {
				if n := links[c.Ino]; n != nil && c.Ino != 0 {
					n.Nlink++
					dir.SetChild(e.Name, n)
					continue
				}
			}
			n := vfs.NewInode(vfsys, unixMode(c.Mode))
			setMeta(n, c)
			switch {
			case c.Mode.IsDir():
				dir.SetChild(e.Name, n)
				if err := walk(n, c); err != nil {
					return err
				}
				continue
			case c.Mode&fs.ModeSymlink != 0:
				n.Target = c.Link
			case c.Mode&fs.ModeDevice != 0:
				n.Rdev = c.Rdev
			case c.Mode.IsRegular():
				n.Data = &blockData{fs: afs, n: c}
			}
			if c.Ino != 0 {
				links[c.Ino] = n
			}
			dir.SetChild(e.Name, n)
		}
		return nil
	}
	if err := walk(root, an); err != nil {
		return nil, err
	}
	vfsys.ReadOnly = true
	return root, nil
}

func setMeta(n *vfs.Inode, an *androidfs.Node) {
	n.Mode = n.Mode&S_IFMT | unixMode(an.Mode)&^S_IFMT
	n.UID, n.GID = an.UID, an.GID
	if !an.Mtime.IsZero() {
		n.Mtime, n.Ctime, n.Atime = an.Mtime, an.Mtime, an.Mtime
	}
	if len(an.Xattrs) > 0 {
		n.Xattr = an.Xattrs
	}
}

// unixMode is mode as Linux has it.
func unixMode(m fs.FileMode) uint32 {
	mode := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		mode |= 0o1000
	}
	switch {
	case m.IsDir():
		mode |= S_IFDIR
	case m&fs.ModeSymlink != 0:
		mode |= S_IFLNK
	case m&fs.ModeNamedPipe != 0:
		mode |= S_IFIFO
	case m&fs.ModeSocket != 0:
		mode |= S_IFSOCK
	case m&fs.ModeCharDevice != 0:
		mode |= S_IFCHR
	case m&fs.ModeDevice != 0:
		mode |= S_IFBLK
	default:
		mode |= S_IFREG
	}
	return mode
}

// blockData is a file's contents, read from the image when they are.
type blockData struct {
	fs   androidfs.FS
	n    *androidfs.Node
	once sync.Once
	r    io.ReaderAt
	err  error
}

func (d *blockData) ReadAt(p []byte, off int64) (int, error) {
	d.once.Do(func() { d.r, d.err = d.fs.Open(d.n) })
	if d.err != nil {
		return 0, d.err
	}
	if off >= d.n.Size {
		return 0, io.EOF
	}
	if rest := d.n.Size - off; int64(len(p)) > rest {
		n, err := d.r.ReadAt(p[:rest], off)
		if err == nil {
			err = io.EOF
		}
		return n, err
	}
	return d.r.ReadAt(p, off)
}

func (d *blockData) Size() int64 { return d.n.Size }
