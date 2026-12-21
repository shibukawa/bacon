package vfs

import (
	"archive/tar"
	"io"
	"path"
	"strings"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// countingReader tracks the offset of a sequential reader that can also seek,
// so tar entries can be referenced by byte range without extraction.
type countingReader struct {
	r   io.ReadSeeker
	off int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.off += int64(n)
	return n, err
}

func (c *countingReader) Seek(off int64, whence int) (int64, error) {
	n, err := c.r.Seek(off, whence)
	if err == nil {
		c.off = n
	}
	return n, err
}

// LayerBlob is an uncompressed layer tar.
type LayerBlob interface {
	io.ReaderAt
	io.ReadSeeker
}

// ApplyLayer merges an uncompressed OCI layer tar into root, honoring
// whiteouts (.wh.name) and opaque directories (.wh..wh..opq).
func ApplyLayer(root *Inode, blob LayerBlob) error { return applyTar(root, blob, true, nil, 0) }

// ApplyLayerID is ApplyLayer for a layer with a store-wide id (BlobData.Layer),
// whose file pages containers can share.
func ApplyLayerID(root *Inode, blob LayerBlob, id uint64) error {
	return applyTar(root, blob, true, nil, id)
}

// Extract unpacks an uncompressed tar into dir, which also serves as the
// root for links in the archive. The file data keeps referring to blob.
func Extract(dir *Inode, blob LayerBlob, chown func(*Inode)) error {
	return applyTar(dir, blob, false, chown, 0)
}

func applyTar(root *Inode, blob LayerBlob, whiteouts bool, chown func(*Inode), id uint64) error {
	if _, err := blob.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if d, ok := blob.(interface{ ReadDone() }); ok {
		defer d.ReadDone() // the tar is read once
	}
	cr := &countingReader{r: blob}
	tr := tar.NewReader(cr)
	w := Walker{Root: root}
	type hardlink struct {
		name, target string
	}
	var links []hardlink
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean("/" + h.Name)
		if name == "/" {
			applyMeta(root, h)
			if chown != nil {
				chown(root)
			}
			continue
		}
		dirPath, base := path.Split(name)
		dir := mkdirAll(w, root, dirPath)
		if dir == nil {
			continue
		}
		if whiteouts && base == ".wh..wh..opq" {
			for _, k := range dir.Names() {
				dir.RemoveChild(k)
			}
			continue
		}
		if whiteouts && strings.HasPrefix(base, ".wh.") {
			dir.RemoveChild(strings.TrimPrefix(base, ".wh."))
			continue
		}
		var n *Inode
		perm := uint32(h.Mode) & 0o7777
		switch h.Typeflag {
		case tar.TypeDir:
			if old := dir.Child(base); old != nil && old.IsDir() {
				applyMeta(old, h)
				if chown != nil {
					chown(old)
				}
				continue
			}
			n = NewInode(root.FS, S_IFDIR|perm)
		case tar.TypeReg, tar.TypeRegA:
			n = NewInode(root.FS, S_IFREG|perm)
			n.Data = &BlobData{R: blob, Off: cr.off, N: h.Size, Layer: id}
		case tar.TypeSymlink:
			n = NewInode(root.FS, S_IFLNK|0o777)
			n.Target = h.Linkname
		case tar.TypeLink:
			links = append(links, hardlink{name, path.Clean("/" + h.Linkname)})
			continue
		case tar.TypeChar:
			n = NewInode(root.FS, S_IFCHR|perm)
			n.Rdev = Mkdev(uint32(h.Devmajor), uint32(h.Devminor))
		case tar.TypeBlock:
			n = NewInode(root.FS, S_IFBLK|perm)
			n.Rdev = Mkdev(uint32(h.Devmajor), uint32(h.Devminor))
		case tar.TypeFifo:
			n = NewInode(root.FS, S_IFIFO|perm)
		default:
			continue
		}
		applyMeta(n, h)
		if chown != nil {
			chown(n)
		}
		dir.SetChild(base, n)
	}
	for _, l := range links {
		t, err := w.Lookup(root, l.target, false)
		if err != nil {
			continue
		}
		dirPath, base := path.Split(l.name)
		dir := mkdirAll(w, root, dirPath)
		if dir == nil {
			continue
		}
		t.mu.Lock()
		t.Nlink++
		t.mu.Unlock()
		dir.SetChild(base, t)
	}
	return nil
}

// Mkdev returns the number of a device as Linux encodes it (st_rdev).
func Mkdev(major, minor uint32) uint64 {
	return uint64(minor&0xff) | uint64(major&0xfff)<<8 | uint64(minor&^0xff)<<12 | uint64(major&^0xfff)<<32
}

// DevMajorMinor returns the parts of a device number.
func DevMajorMinor(rdev uint64) (major, minor uint32) {
	return uint32(rdev>>8&0xfff | rdev>>32&^0xfff), uint32(rdev&0xff | rdev>>12&^0xff)
}

func applyMeta(n *Inode, h *tar.Header) {
	n.UID, n.GID = uint32(h.Uid), uint32(h.Gid)
	if !h.ModTime.IsZero() {
		n.Mtime = h.ModTime
		n.Atime = h.ModTime
		n.Ctime = h.ModTime
	}
	if n.IsDir() {
		n.Mode = S_IFDIR | uint32(h.Mode)&0o7777
	}
	for k, v := range h.PAXRecords {
		if strings.HasPrefix(k, "SCHILY.xattr.") {
			if n.Xattr == nil {
				n.Xattr = map[string][]byte{}
			}
			n.Xattr[strings.TrimPrefix(k, "SCHILY.xattr.")] = []byte(v)
		}
	}
}

func mkdirAll(w Walker, root *Inode, dirPath string) *Inode {
	cur := root
	for _, p := range strings.Split(dirPath, "/") {
		if p == "" {
			continue
		}
		c := cur.Child(p)
		if c == nil {
			c = NewInode(root.FS, S_IFDIR|0o755)
			c.Mtime = time.Unix(0, 0)
			cur.SetChild(p, c)
		} else if c.IsSymlink() {
			t, err := w.Lookup(cur, c.Target, true)
			if err != nil || !t.IsDir() {
				return nil
			}
			c = t
		} else if !c.IsDir() {
			return nil
		}
		cur = c
	}
	return cur
}
