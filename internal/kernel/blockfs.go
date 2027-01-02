package kernel

import (
	"encoding/binary"
	"hash/fnv"
	"io"
	"io/fs"
	"sync"

	"github.com/shibukawa/bacon/internal/androidfs"
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/pcache"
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
	data := f.Inode.Contents()
	afs, err := androidfs.Open(io.NewSectionReader(data, off, size))
	if err != nil {
		f.DecRef()
		return nil, EINVAL // no ext4 nor EROFS there
	}
	var id uint64
	if f.Inode.Host == "" && f.Inode.Remote == nil {
		if base := dataID(data); base != 0 {
			id = mixID(base, uint64(off))
		}
	}
	root, err := blockTree(afs, id)
	if err != nil {
		f.DecRef()
		return nil, EIO
	}
	return root, nil
}

// blockTree is the tree of afs, read-only. id is the image's (dataID), 0 if
// it has none.
func blockTree(afs androidfs.FS, id uint64) (*vfs.Inode, error) {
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
				n.Data = &blockData{fs: afs, n: c, image: id}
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
	fs    androidfs.FS
	n     *androidfs.Node
	image uint64 // the image's dataID; 0: none
	once  sync.Once
	r     io.ReaderAt
	err   error
}

// PageKey offers the file's pages to the cross-container page cache, as
// inodeReader does those of image files, if the image is one (or a file of
// such an image's, an APEX's payload in system.img): the cache holds them
// then, outside the container's memory, once for all containers, and the
// host may take them back. Else each container kept its own copy of what
// the APEXes map (libraries, ART's boot image), some 330 MB for Android.
func (d *blockData) PageKey(off, size int64) (pcache.Key, func([]byte), bool) {
	if d.image == 0 || off < 0 || off >= d.n.Size {
		return pcache.Key{}, nil, false
	}
	n := min(d.n.Size-off, size)
	k := pcache.Key{Layer: dataID(d), Off: uint64(off), N: uint32(n)}
	return k, func(p []byte) { d.ReadAt(p[:n], off) }, true
}

// dataID identifies the bytes of data, a file of an image layer or of a
// file system image in one, among all of bacon's (as pcache.Key.Layer
// does a layer): 0 if they may change. It is a hash, whose collisions
// with others are as unlikely as those of the layers' own IDs.
func dataID(data vfs.Data) uint64 {
	switch d := data.(type) {
	case *vfs.BlobData:
		if d.Layer != 0 {
			return mixID(d.Layer, uint64(d.Off))
		}
	case *blockData:
		if d.image != 0 {
			return mixID(d.image, d.n.Ino)
		}
	}
	return 0
}

func mixID(a, b uint64) uint64 {
	h := fnv.New64a()
	binary.Write(h, binary.LittleEndian, [2]uint64{a, b})
	return h.Sum64() | 1 // not 0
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
