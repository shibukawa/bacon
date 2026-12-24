package androidfs

import (
	"io"
	"io/fs"
	"time"
)

// FS is a read-only file system of an image: ext4 or EROFS.
type FS interface {
	// Root is the root directory.
	Root() (*Node, error)
	// ReadDir lists a directory, without "." and "..".
	ReadDir(dir *Node) ([]DirEntry, error)
	// Open reads a regular file's contents.
	Open(n *Node) (io.ReaderAt, error)
}

// Node is an inode of an image.
type Node struct {
	Ino      uint64
	Mode     fs.FileMode // type and permission bits, as io/fs has them
	UID, GID uint32
	Size     int64
	Mtime    time.Time
	Link     string            // a symbolic link's target
	Rdev     uint64            // a device's number (Linux's encoding)
	Xattrs   map[string][]byte // full names, as security.selinux
	impl     any
}

// DirEntry is a name in a directory.
type DirEntry struct {
	Name string
	Node *Node
}

// Open reads an image's file system: ext4 or EROFS, by their superblocks.
func Open(r io.ReaderAt) (FS, error) {
	var b [1024 + 64]byte
	if _, err := r.ReadAt(b[:], 0); err != nil {
		return nil, err
	}
	switch {
	case le32(b[1024:]) == erofsMagic:
		return OpenEROFS(r)
	case le16(b[1024+56:]) == ext4Magic:
		return OpenExt4(r)
	}
	return nil, errUnknownFS
}

// Walk visits every node below root (root first, then each directory's
// entries sorted by name), with its path relative to root ("" for root).
func Walk(f FS, fn func(path string, n *Node) error) error {
	root, err := f.Root()
	if err != nil {
		return err
	}
	return walk(f, "", root, fn)
}

func walk(f FS, path string, n *Node, fn func(string, *Node) error) error {
	if err := fn(path, n); err != nil {
		return err
	}
	if !n.Mode.IsDir() {
		return nil
	}
	ents, err := f.ReadDir(n)
	if err != nil {
		return err
	}
	sortEntries(ents)
	for _, e := range ents {
		p := e.Name
		if path != "" {
			p = path + "/" + e.Name
		}
		if err := walk(f, p, e.Node, fn); err != nil {
			return err
		}
	}
	return nil
}

// modeFromUnix turns st_mode into an io/fs mode.
func modeFromUnix(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	if m&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	switch m & 0o170000 {
	case 0o040000:
		mode |= fs.ModeDir
	case 0o120000:
		mode |= fs.ModeSymlink
	case 0o020000:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case 0o060000:
		mode |= fs.ModeDevice
	case 0o010000:
		mode |= fs.ModeNamedPipe
	case 0o140000:
		mode |= fs.ModeSocket
	}
	return mode
}

// xattrPrefixes are the prefixes of the name indexes of ext4 and EROFS.
var xattrPrefixes = map[uint8]string{
	1: "user.", 2: "system.posix_acl_access", 3: "system.posix_acl_default",
	4: "trusted.", 6: "security.", 7: "system.", 8: "system.richacl",
}
