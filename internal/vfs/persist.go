package vfs

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// A Store keeps a file tree (a build cache mount) across runs: file data in
// Dir/data, Linux metadata in Dir/index.json.

type storedInode struct {
	Path   string
	Mode   uint32
	UID    uint32            `json:",omitempty"`
	GID    uint32            `json:",omitempty"`
	Rdev   uint64            `json:",omitempty"`
	Mtime  time.Time         //
	Target string            `json:",omitempty"`
	File   string            `json:",omitempty"` // name in Dir/data
	Link   string            `json:",omitempty"` // path of an earlier entry
	Xattr  map[string][]byte `json:",omitempty"`
}

// LoadTree reads a tree saved by SaveTree. A missing index yields nil.
func LoadTree(dir string) (*Inode, error) {
	b, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ents []storedInode
	if err := json.Unmarshal(b, &ents); err != nil {
		return nil, err
	}
	root, err := NewStoredTree(dir)
	if err != nil {
		return nil, err
	}
	nodes := map[string]*Inode{}
	for _, e := range ents {
		n := root
		if e.Path != "/" {
			parent := nodes[path.Dir(e.Path)]
			if parent == nil {
				continue
			}
			if e.Link != "" {
				if t := nodes[e.Link]; t != nil {
					t.Nlink++
					parent.SetChild(path.Base(e.Path), t)
				}
				continue
			}
			n = NewInode(root.FS, e.Mode)
			if e.File != "" {
				p := filepath.Join(root.FS.Upper, e.File)
				fi, err := os.Stat(p)
				if err != nil {
					continue
				}
				n.Data = &HostData{Path: p, size: fi.Size(), private: true, fs: root.FS}
				if id, err := strconv.ParseUint(e.File[1:], 36, 64); err == nil && id > root.FS.seq.Load() {
					root.FS.seq.Store(id)
				}
			}
			parent.SetChild(path.Base(e.Path), n)
		}
		n.Mode, n.UID, n.GID, n.Rdev, n.Target, n.Xattr = e.Mode, e.UID, e.GID, e.Rdev, e.Target, e.Xattr
		nodes[e.Path] = n
	}
	// Adding children touched the directories.
	for _, e := range ents {
		if n := nodes[e.Path]; n != nil {
			n.Mtime, n.Atime, n.Ctime = e.Mtime, e.Mtime, e.Mtime
		}
	}
	return root, nil
}

// NewStoredTree returns an empty tree that keeps its data in dir.
func NewStoredTree(dir string) (*Inode, error) {
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		return nil, err
	}
	return NewDir(NewFS(data), 0o755), nil
}

// SaveTree writes the index of a tree made by NewStoredTree or LoadTree,
// closes its files and deletes data that is no longer referenced. The tree
// must not be in use.
func SaveTree(dir string, root *Inode) error {
	var ents []storedInode
	seen := map[*Inode]string{}
	used := map[string]bool{}
	var walk func(p string, n *Inode) error
	walk = func(p string, n *Inode) error {
		if first, ok := seen[n]; ok {
			ents = append(ents, storedInode{Path: p, Link: first})
			return nil
		}
		e := storedInode{Path: p, Mode: n.Mode, UID: n.UID, GID: n.GID, Rdev: n.Rdev, Mtime: n.Mtime, Target: n.Target, Xattr: n.Xattr}
		switch n.Mode & S_IFMT {
		case S_IFSOCK:
			return nil
		case S_IFREG:
			h, ok := n.Data.(*HostData)
			if !ok || h.fs != root.FS {
				// Contents still in a layer (cache seeded from an image).
				d := n.Data
				n.Data, n.FS = nil, root.FS
				w, err := root.FS.newData()
				if err != nil {
					n.Data = d
					return err
				}
				if err := copyData(w, d); err != nil {
					return err
				}
				n.Data = w
				h = w.(*HostData)
			}
			e.File = filepath.Base(h.Path)
			used[e.File] = true
		}
		seen[n] = p
		ents = append(ents, e)
		if n.IsDir() {
			for _, name := range n.Names() {
				if err := walk(path.Join(p, name), n.Child(name)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk("/", root); err != nil {
		return err
	}
	root.FS.CloseFiles()
	b, err := json.Marshal(ents)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "index.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "index.json")); err != nil {
		return err
	}
	files, _ := os.ReadDir(root.FS.Upper)
	for _, f := range files {
		if !used[f.Name()] {
			os.Remove(filepath.Join(root.FS.Upper, f.Name()))
		}
	}
	return nil
}

func copyData(w WritableData, d Data) error {
	if d == nil {
		return nil
	}
	buf := make([]byte, 1<<20)
	for off, size := int64(0), d.Size(); off < size; {
		n, err := d.ReadAt(buf, off)
		if n == 0 {
			return err
		}
		if _, err := w.WriteAt(buf[:n], off); err != nil {
			return err
		}
		off += int64(n)
	}
	return nil
}
