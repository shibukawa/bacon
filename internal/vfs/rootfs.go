package vfs

import (
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// A container's root file system exists as a tree in the memory of the process
// that runs it; on disk are only the contents of its files, in the image
// layers and in the writable layer. SaveRoot writes the tree itself, so that
// another process can go on with it (LoadRoot).

const rootVersion = 1

type savedRoot struct {
	Version int
	Seq     uint64 // of the files in the writable layer
	Nodes   []savedNode
}

// savedNode is a directory entry. Parents come before their children; the
// first node is the root.
type savedNode struct {
	Name   string
	Parent int // index of the directory
	Link   int // > 0: another name of this node, and nothing below is set

	Ino                 uint64
	Mode, UID, GID      uint32
	Rdev                uint64
	Nlink               uint32
	Atime, Mtime, Ctime savedTime
	Target              string
	Xattr               map[string][]byte

	// Contents of a regular file.
	Kind    int
	Layer   int // savedBlob: index of the image layer
	LayerID uint64
	Off, N  int64
	File    string           // savedUpper: name in the writable layer
	Mem     []byte           // savedMem: the contents, or of a file with holes:
	Pieces  map[int64][]byte // by offset; N is the size
}

const (
	savedBlob  = 1
	savedUpper = 2
	savedMem   = 3
)

// savedTime holds any time, unlike time.Time.UnixNano.
type savedTime struct {
	Sec  int64
	Nsec int32
}

func saveTime(t time.Time) savedTime   { return savedTime{t.Unix(), int32(t.Nanosecond())} }
func (t savedTime) restore() time.Time { return time.Unix(t.Sec, int64(t.Nsec)) }

// SaveRoot writes the tree at root, which must not be in use. layers are the
// image layers it was made from. What is mounted in it is left out, and so are
// files that stand for a host file (bind mounts of a single file).
func SaveRoot(w io.Writer, root *Inode, layers []io.ReaderAt) error {
	s := savedRoot{Version: rootVersion, Seq: root.FS.seq.Load()}
	layer := map[io.ReaderAt]int{}
	for i, l := range layers {
		layer[l] = i
	}
	seen := map[*Inode]int{}
	var walk func(name string, parent int, n *Inode) error
	walk = func(name string, parent int, n *Inode) error {
		if first, ok := seen[n]; ok {
			s.Nodes = append(s.Nodes, savedNode{Name: name, Parent: parent, Link: first})
			return nil
		}
		id := len(s.Nodes)
		seen[n] = id
		r := savedNode{
			Name: name, Parent: parent, Ino: n.Ino, Mode: n.Mode, UID: n.UID, GID: n.GID, Rdev: n.Rdev, Nlink: n.Nlink,
			Atime: saveTime(n.Atime), Mtime: saveTime(n.Mtime), Ctime: saveTime(n.Ctime), Target: n.Target, Xattr: n.Xattr,
		}
		switch d := n.Data.(type) {
		case nil:
		case *BlobData:
			i, ok := layer[d.R]
			if !ok {
				return fmt.Errorf("vfs: %s is in an unknown layer", name)
			}
			r.Kind, r.Layer, r.LayerID, r.Off, r.N = savedBlob, i, d.Layer, d.Off, d.N
		case *HostData:
			if !d.private || filepath.Dir(d.Path) != filepath.Clean(root.FS.Upper) {
				return fmt.Errorf("vfs: %s is not in the writable layer", name)
			}
			r.Kind, r.File = savedUpper, filepath.Base(d.Path)
		case *MemData:
			r.Kind = savedMem
			d.mu.RLock()
			var dense int64
			d.each(func(off int64, b []byte) error {
				if off == dense {
					dense += int64(len(b))
				}
				return nil
			})
			if dense == d.size {
				r.Mem = make([]byte, d.size)
				d.each(func(off int64, b []byte) error { copy(r.Mem[off:], b); return nil })
			} else {
				r.N, r.Pieces = d.size, map[int64][]byte{}
				d.each(func(off int64, b []byte) error { r.Pieces[off] = slices.Clone(b); return nil })
			}
			d.mu.RUnlock()
		default:
			return fmt.Errorf("vfs: cannot save %s of type %T", name, d)
		}
		s.Nodes = append(s.Nodes, r)
		if !n.IsDir() {
			return nil
		}
		for name, c := range n.Entries() {
			if c.Host != "" {
				continue
			}
			if err := walk(name, id, c); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("", 0, root); err != nil {
		return err
	}
	return gob.NewEncoder(w).Encode(&s)
}

// LoadRoot reads a tree written by SaveRoot. upper is the directory of its
// writable layer, where files that the tree does not use are deleted.
func LoadRoot(r io.Reader, upper string, layers []io.ReaderAt) (*Inode, error) {
	var s savedRoot
	if err := gob.NewDecoder(r).Decode(&s); err != nil {
		return nil, err
	}
	if s.Version != rootVersion {
		return nil, fmt.Errorf("vfs: tree of unknown version %d", s.Version)
	}
	if len(s.Nodes) == 0 {
		return nil, fmt.Errorf("vfs: empty tree")
	}
	fs := NewFS(upper)
	fs.seq.Store(s.Seq)
	nodes := make([]*Inode, len(s.Nodes))
	used := map[string]bool{}
	var maxIno uint64
	for i, e := range s.Nodes {
		if i > 0 && (e.Parent < 0 || e.Parent >= i || nodes[e.Parent].children == nil) || e.Link < 0 || e.Link > 0 && e.Link >= i {
			return nil, fmt.Errorf("vfs: damaged tree at %q", e.Name)
		}
		n := nodes[e.Link]
		if e.Link == 0 {
			n = &Inode{
				Ino: e.Ino, Mode: e.Mode, UID: e.UID, GID: e.GID, Rdev: e.Rdev, Nlink: e.Nlink,
				Atime: e.Atime.restore(), Mtime: e.Mtime.restore(), Ctime: e.Ctime.restore(),
				Target: e.Target, Xattr: e.Xattr, FS: fs,
			}
			maxIno = max(maxIno, e.Ino)
			switch e.Kind {
			case savedBlob:
				if e.Layer < 0 || e.Layer >= len(layers) {
					return nil, fmt.Errorf("vfs: %q is in an unknown layer", e.Name)
				}
				n.Data = &BlobData{R: layers[e.Layer], Off: e.Off, N: e.N, Layer: e.LayerID}
			case savedUpper:
				used[e.File] = true
				n.Data = &HostData{Path: filepath.Join(upper, e.File), private: true, fs: fs}
			case savedMem:
				m := newMemData(e.Mem)
				for off, b := range e.Pieces {
					m.WriteAt(b, off)
				}
				m.size = max(m.size, e.N)
				n.Data = m
			}
			if n.IsDir() {
				n.children, n.loaded = map[string]*Inode{}, true
			}
		}
		nodes[i] = n
		if i == 0 {
			if !n.IsDir() {
				return nil, fmt.Errorf("vfs: the root of the tree is not a directory")
			}
			n.Parent = n
			continue
		}
		// Not SetChild, which changes times and link counts.
		dir := nodes[e.Parent]
		dir.children[e.Name] = n
		if n.IsDir() {
			n.Parent = dir
		}
	}
	// Inodes made from now on must have other numbers.
	for {
		cur := inoCounter.Load()
		if cur >= maxIno || inoCounter.CompareAndSwap(cur, maxIno) {
			break
		}
	}
	ents, err := os.ReadDir(upper)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, e := range ents {
		if !used[e.Name()] {
			os.Remove(filepath.Join(upper, e.Name()))
		}
	}
	return nodes[0], nil
}
