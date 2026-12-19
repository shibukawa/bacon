package vfs

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Copying files into and out of a container's tree (docker cp).

// Export writes n to a tar: as entry name, with everything below it. Host
// directories mounted below are included, /proc and other virtual file
// systems are not. The tar is not closed.
func Export(tw *tar.Writer, n *Inode, name string) error {
	if n.Mode&S_IFMT == S_IFSOCK {
		return fmt.Errorf("%s: sockets cannot be copied", name)
	}
	d := &differ{s: &Snapshot{}, tw: tw, skip: func(string) bool { return false }, links: map[*Inode]string{}, mounts: true}
	d.name = func(p string) string {
		if p == "/" {
			return name
		}
		return strings.TrimSuffix(name, "/") + p
	}
	if err := d.emit("/", n); err != nil || !n.IsDir() {
		return err
	}
	return d.dir("/", n, nil)
}

// ImportOptions control Import.
type ImportOptions struct {
	// KeepType refuses to replace a directory by something else, or the
	// other way round.
	KeepType bool
	// Owner, if set, owns the files instead of the IDs in the archive.
	Owner *[2]uint32
	// Notify, if set, is told about each change.
	Notify HostNotify
}

// Import unpacks the tar r into directory dir of the tree at w.Root, which may
// be in use.
func Import(w Walker, dir *Inode, r io.Reader, o ImportOptions) error {
	if o.Notify == nil {
		o.Notify = func(*Inode, string, *Inode, HostEvent) {}
	}
	type dirTime struct {
		n *Inode
		t time.Time
	}
	var times []dirTime // set at the end: new entries change them
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean("/" + h.Name)
		at, base := dir, "."
		if name != "/" {
			var parent string
			parent, base = path.Split(name)
			if at, err = importParent(w, dir, parent, o); err != nil {
				return fmt.Errorf("%s: %w", h.Name, err)
			}
		}
		n, err := importEntry(w, dir, at, base, h, tr, o)
		if err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
		if n != nil && n.IsDir() && !h.ModTime.IsZero() {
			times = append(times, dirTime{n, h.ModTime})
		}
	}
	for _, d := range times {
		d.n.SetTimes(d.n.Atime, d.t)
	}
	return nil
}

// importParent returns directory p below dir, creating what is missing.
func importParent(w Walker, dir *Inode, p string, o ImportOptions) (*Inode, error) {
	cur := cross(dir)
	for _, part := range strings.Split(p, "/") {
		if part == "" {
			continue
		}
		next, err := w.Lookup(cur, part, true)
		if err == ENOENT {
			if next, err = cur.Create(part, S_IFDIR|0o755, 0, 0); err == nil {
				o.Notify(cur, part, next, HostCreated)
			}
		}
		if err != nil {
			return nil, err
		}
		if !next.IsDir() {
			return nil, ENOTDIR
		}
		cur = next
	}
	return cur, nil
}

var errKeepType = errors.New("cannot replace a directory by a file, or a file by a directory")

// importEntry makes one entry of the tar in directory at. Links in the
// archive are relative to dir.
func importEntry(w Walker, dir, at *Inode, base string, h *tar.Header, r io.Reader, o ImportOptions) (*Inode, error) {
	uid, gid := uint32(h.Uid), uint32(h.Gid)
	if o.Owner != nil {
		uid, gid = o.Owner[0], o.Owner[1]
	}
	if at.ReadOnly() {
		return nil, EROFS
	}
	mode := uint32(h.Mode) & 0o7777
	switch h.Typeflag {
	case tar.TypeDir:
		mode |= S_IFDIR
	case tar.TypeReg, tar.TypeRegA, tar.TypeLink:
		mode |= S_IFREG
	case tar.TypeSymlink:
		mode = S_IFLNK | 0o777
	case tar.TypeChar:
		mode |= S_IFCHR
	case tar.TypeBlock:
		mode |= S_IFBLK
	case tar.TypeFifo:
		mode |= S_IFIFO
	default:
		return nil, nil // not a file
	}

	link := "" // target of a symbolic link
	if h.Typeflag == tar.TypeSymlink {
		link = h.Linkname
	}
	var old *Inode
	if base == "." {
		old = cross(at)
	} else if old = at.Child(base); old != nil {
		old = cross(old)
	}
	if old != nil && old.IsDir() && h.Typeflag == tar.TypeDir {
		old.ChangeMeta(func() {
			old.mu.Lock()
			old.Mode, old.UID, old.GID, old.Ctime = mode, uid, gid, time.Now()
			old.mu.Unlock()
		})
		return old, nil
	}
	var target *Inode
	if h.Typeflag == tar.TypeLink {
		var err error
		if target, err = w.Lookup(dir, strings.TrimPrefix(path.Clean("/"+h.Linkname), "/"), false); err != nil {
			return nil, fmt.Errorf("link to %s: %w", h.Linkname, err)
		}
		if target.IsDir() || target.FS != at.FS {
			return nil, EXDEV
		}
		if target == old {
			return nil, nil
		}
	}
	if old != nil {
		if old.Host != "" && at.Host == "" {
			return nil, EBUSY // a bind mount
		}
		if old.IsDir() != (h.Typeflag == tar.TypeDir) && o.KeepType {
			return nil, errKeepType
		}
		remove := at.Unlink
		if old.IsDir() {
			remove = at.Rmdir // only an empty one
		}
		if err := remove(base); err != nil {
			return nil, err
		}
		o.Notify(at, base, old, HostRemoved)
	}

	if target != nil {
		n := target
		if target.Host != "" {
			if err := at.LinkHost(base, target); err != nil {
				return nil, err
			}
			n = at.Child(base)
		} else {
			target.mu.Lock()
			target.Nlink++
			target.mu.Unlock()
			at.SetChild(base, target)
		}
		o.Notify(at, base, n, HostCreated)
		return n, nil
	}
	n, err := at.create(base, mode, uid, gid, link)
	if err != nil {
		return nil, err
	}
	switch h.Typeflag {
	case tar.TypeChar, tar.TypeBlock:
		n.Rdev = Mkdev(uint32(h.Devmajor), uint32(h.Devminor))
	case tar.TypeReg, tar.TypeRegA:
		d, err := n.Writable()
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(io.NewOffsetWriter(d, 0), r); err != nil {
			return nil, err
		}
	}
	n.mu.Lock()
	for k, v := range h.PAXRecords {
		if k, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
			if n.Xattr == nil {
				n.Xattr = map[string][]byte{}
			}
			n.Xattr[k] = []byte(v)
		}
	}
	n.mu.Unlock()
	if !h.ModTime.IsZero() {
		n.SetTimes(n.Atime, h.ModTime)
	}
	o.Notify(at, base, n, HostCreated)
	return n, nil
}
