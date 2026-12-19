package vfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Checkpoints (container fork): a Saver turns file system trees into an
// Image, records that refer to each other by number, and a Loader (usually
// in another process) builds the trees again. Every inode, data object and
// file system is saved once, so hard links, parent pointers and mounts keep
// their shape. Image layer contents stay in the layer files; in-memory files
// go to a blob stream; files of a writable layer on disk are copied to the
// new layer's directory.

// Image is a saved set of trees. References are index+1; 0 is nil.
type Image struct {
	Inodes []InodeImage
	Datas  []DataImage
	FSs    []FSImage
}

// InodeImage is a saved inode.
type InodeImage struct {
	Ino                 uint64
	Mode, UID, GID      uint32
	Rdev                uint64
	Nlink               uint32
	Atime, Mtime, Ctime time.Time
	Loaded              bool
	Target, Host        string
	Xattr               map[string][]byte
	SelfLink            bool
	Parent, Mounted     int
	Data, FS            int
	Children            map[string]int
	HostMtime           time.Time // state of the host file last seen
	HostSize            int64
	HostMode, Gone      bool
	// Ext > 0: the loader's Ext supplies the inode (kernel-generated).
	Ext int
}

// Data kinds.
const (
	DataMem  = 1 // contents in the blob stream (Mem), N bytes with the holes
	DataBlob = 2 // N bytes at Off of layer file Layer
	DataHost = 3 // host file Path
)

// DataImage is saved file contents.
type DataImage struct {
	Kind     int
	Off, N   int64
	Layer    string // layer file path (DataBlob)
	LayerID  uint64
	Path     string // DataHost
	Size     int64
	Private  bool // in the writable layer: copied, owned by the copy
	Unlinked bool
	Touched  int64      // see HostData.touched
	Mem      []MemImage // DataMem
}

// MemImage is a piece of an in-memory file: N bytes at At, from Off of the
// blob stream.
type MemImage struct{ At, Off, N int64 }

// FSImage is a saved file system.
type FSImage struct {
	Upper    string
	Seq      uint64
	Dev      uint64
	ReadOnly bool
	HostPerm uint32
	HostDir  string // of a bind mount, see hostRoot
	Limit    int64  `json:",omitempty"`
	Root     int    `json:",omitempty"` // inode of FS.Root, by which Limit counts
	Used     int64  `json:",omitempty"` // the estimate of the bytes in it (FS.reserve)
}

// Saver saves trees. The source must not change meanwhile.
type Saver struct {
	// Upper maps writable-layer directories of the source to those of the
	// copy, where its files are copied.
	Upper map[string]string
	// As maps those of the copy to where they will be when it is loaded,
	// if it is moved before (which the image records).
	As map[string]string
	// Layers names the files of layer readers (BlobData.R).
	Layers map[io.ReaderAt]string
	// Blob stores contents of an in-memory file and returns its offset in
	// the blob stream.
	Blob func(p []byte) (int64, error)
	// Ext, if set, reports inodes the kernel provides itself on load
	// (ext > 0), and kernel-generated ones saved as plain inodes without
	// their behavior (plain).
	Ext func(n *Inode) (ext int, plain bool)

	img    Image
	inodes map[*Inode]int
	datas  map[Data]int
	cloned map[string]bool // writable layers copied as a whole, by directory
	fss    map[*FS]int

	copies  chan copyJob // to the goroutines that copy files; see Wait
	copying sync.WaitGroup
	copyMu  sync.Mutex
	copyErr error
}

// copyJob copies the host file h to path.
type copyJob struct {
	h    *HostData
	path string
}

// copyWorkers is how many files are copied at once. Creating files costs
// most (on Windows about 80µs each, and the file system lets few run at
// once), so a few in parallel save a fifth to a third.
const copyWorkers = 8

func (s *Saver) init() {
	if s.inodes == nil {
		s.inodes = map[*Inode]int{}
		s.datas = map[Data]int{}
		s.fss = map[*FS]int{}
	}
}

// Image returns what was saved.
func (s *Saver) Image() *Image { return &s.img }

// FS saves fs and returns its number.
func (s *Saver) FS(fs *FS) int {
	if fs == nil {
		return 0
	}
	s.init()
	if id, ok := s.fss[fs]; ok {
		return id
	}
	upper := fs.Upper
	if u, ok := s.Upper[fs.Upper]; ok {
		upper = s.as(u)
	}
	s.img.FSs = append(s.img.FSs, FSImage{Upper: upper, Seq: fs.seq.Load(), Dev: fs.Dev, ReadOnly: fs.ReadOnly, HostPerm: fs.HostPerm, HostDir: fs.host.path(), Limit: fs.Limit, Used: fs.used.Load()})
	id := len(s.img.FSs)
	s.fss[fs] = id
	return id
}

// Inode saves n and everything it links to, and returns its number.
func (s *Saver) Inode(n *Inode) (int, error) {
	if n == nil {
		return 0, nil
	}
	s.init()
	if id, ok := s.inodes[n]; ok {
		return id, nil
	}
	ext, plain := 0, false
	if s.Ext != nil {
		ext, plain = s.Ext(n)
	}
	s.img.Inodes = append(s.img.Inodes, InodeImage{})
	id := len(s.img.Inodes)
	s.inodes[n] = id
	if ext > 0 {
		s.img.Inodes[id-1] = InodeImage{Ext: ext}
		return id, nil
	}
	n.mu.Lock()
	r := InodeImage{
		Ino: n.Ino, Mode: n.Mode, UID: n.UID, GID: n.GID, Rdev: n.Rdev, Nlink: n.Nlink,
		Atime: n.Atime, Mtime: n.Mtime, Ctime: n.Ctime,
		Loaded: n.loaded, Target: n.Target, Host: n.Host, SelfLink: n.SelfLink,
		HostMtime: n.host.mtime, HostSize: n.host.size, HostMode: n.hostMode, Gone: n.gone,
	}
	if n.Xattr != nil {
		r.Xattr = make(map[string][]byte, len(n.Xattr))
		for k, v := range n.Xattr {
			r.Xattr[k] = append([]byte(nil), v...)
		}
	}
	var children map[string]*Inode
	if n.children != nil && n.GenDir == nil && !plain {
		children = make(map[string]*Inode, len(n.children))
		for k, v := range n.children {
			children[k] = v
		}
	}
	parent, mounted, data, fs := n.Parent, n.Mounted, n.Data, n.FS
	if plain {
		r.Loaded, mounted, data = true, nil, nil
		if parent != n {
			parent = nil
		}
		if n.IsDir() {
			children = map[string]*Inode{}
		}
	}
	n.mu.Unlock()
	r.FS = s.FS(fs)
	if fs != nil && fs.Root == n {
		s.img.FSs[r.FS-1].Root = id
	}
	var err error
	if r.Data, err = s.Data(data); err != nil {
		return 0, err
	}
	if parent == n {
		r.Parent = id
	} else if r.Parent, err = s.Inode(parent); err != nil {
		return 0, err
	}
	if r.Mounted, err = s.Inode(mounted); err != nil {
		return 0, err
	}
	if children != nil {
		r.Children = make(map[string]int, len(children))
		for k, v := range children {
			if r.Children[k], err = s.Inode(v); err != nil {
				return 0, err
			}
		}
	}
	s.img.Inodes[id-1] = r
	return id, nil
}

// Each calls fn for every inode saved so far.
func (s *Saver) Each(fn func(n *Inode, id int)) {
	for n, id := range s.inodes {
		fn(n, id)
	}
}

// Data saves file contents and returns their number.
func (s *Saver) Data(d Data) (int, error) {
	if d == nil {
		return 0, nil
	}
	s.init()
	if id, ok := s.datas[d]; ok {
		return id, nil
	}
	var r DataImage
	switch d := d.(type) {
	case *MemData:
		d.mu.RLock()
		r = DataImage{Kind: DataMem, N: d.size}
		err := d.each(func(at int64, b []byte) error {
			off, err := s.Blob(b)
			r.Mem = append(r.Mem, MemImage{At: at, Off: off, N: int64(len(b))})
			return err
		})
		d.mu.RUnlock()
		if err != nil {
			return 0, err
		}
	case *BlobData:
		name, ok := s.Layers[d.R]
		if !ok {
			return 0, fmt.Errorf("vfs: file contents in an unknown layer")
		}
		r = DataImage{Kind: DataBlob, Off: d.Off, N: d.N, Layer: name, LayerID: d.Layer}
	case *HostData:
		var err error
		if r, err = s.hostData(d); err != nil {
			return 0, err
		}
	default:
		return 0, fmt.Errorf("vfs: cannot save file data of type %T", d)
	}
	s.img.Datas = append(s.img.Datas, r)
	id := len(s.img.Datas)
	s.datas[d] = id
	return id, nil
}

// hostData saves a host file. Files of the writable layer are private to the
// container and get copied into the new layer; other host files (bind
// mounts) are shared with the host, so the copy refers to the same path.
func (s *Saver) hostData(h *HostData) (DataImage, error) {
	h.mu.RLock()
	r := DataImage{Kind: DataHost, Path: h.Path, Size: h.size, Private: h.private, Unlinked: h.unlinked, Touched: h.touched.Load()}
	h.mu.RUnlock()
	if !h.private {
		if !r.Unlinked {
			r.Size = h.Size()
		}
		return r, nil
	}
	dir, ok := s.Upper[filepath.Dir(h.Path)]
	if !ok || dir == "" {
		return r, fmt.Errorf("vfs: no writable layer to copy %s into", h.Path)
	}
	dst := filepath.Join(dir, filepath.Base(h.Path))
	r.Path = filepath.Join(s.as(dir), filepath.Base(h.Path))
	// The container is stopped, and its files have everything written to
	// them: where the system can, the first file of a writable layer copies
	// all of it at once. Unlinked files are not in it.
	src := filepath.Dir(h.Path)
	cloned, tried := s.cloned[src]
	if !tried {
		err := cloneDir(src, dir)
		if err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return r, err
		}
		cloned = err == nil
		if s.cloned == nil {
			s.cloned = map[string]bool{}
		}
		s.cloned[src] = cloned
	}
	if cloned && !r.Unlinked {
		return r, nil
	}
	if s.copies == nil {
		s.copies = make(chan copyJob)
		for range copyWorkers {
			s.copying.Add(1)
			go s.copyFiles()
		}
	}
	s.copies <- copyJob{h, dst}
	return r, nil
}

// as is where the copy's directory dir will be when it is loaded.
func (s *Saver) as(dir string) string {
	if a, ok := s.As[dir]; ok {
		return a
	}
	return dir
}

// Wait waits for the files being copied and returns the first error. It
// must be called after saving, before the files may change.
func (s *Saver) Wait() error {
	if s.copies != nil {
		close(s.copies)
		s.copying.Wait()
		s.copies = nil
	}
	return s.copyErr
}

func (s *Saver) copyFiles() {
	defer s.copying.Done()
	buf := make([]byte, 1<<20)
	for j := range s.copies {
		if err := copyHost(j.h, j.path, buf); err != nil {
			s.copyMu.Lock()
			if s.copyErr == nil {
				s.copyErr = err
			}
			s.copyMu.Unlock()
		}
	}
}

func copyHost(h *HostData, path string, buf []byte) error {
	f, err := openHost(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer f.Close()
	for off := int64(0); ; {
		n, rerr := h.ReadAt(buf, off)
		if n > 0 {
			if _, err := f.WriteAt(buf[:n], off); err != nil {
				return err
			}
			off += int64(n)
		}
		if rerr == io.EOF || n == 0 {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// Loader builds trees from an Image.
type Loader struct {
	Img *Image
	// Layers opens layer files by name.
	Layers map[string]io.ReaderAt
	// Blob reads n bytes at off of the blob stream.
	Blob func(off, n int64) ([]byte, error)
	// Ext supplies the inodes saved with an Ext number.
	Ext func(ext int) *Inode

	inodes []*Inode
	datas  []Data
	fss    []*FS
}

func (l *Loader) init() {
	if l.inodes == nil {
		l.inodes = make([]*Inode, len(l.Img.Inodes))
		l.datas = make([]Data, len(l.Img.Datas))
		l.fss = make([]*FS, len(l.Img.FSs))
	}
}

// FS returns file system id.
func (l *Loader) FS(id int) *FS {
	if id == 0 {
		return nil
	}
	l.init()
	if fs := l.fss[id-1]; fs != nil {
		return fs
	}
	r := l.Img.FSs[id-1]
	fs := &FS{Upper: r.Upper, Dev: r.Dev, ReadOnly: r.ReadOnly, HostPerm: r.HostPerm, Limit: r.Limit}
	fs.seq.Store(r.Seq)
	fs.used.Store(r.Used)
	if r.HostDir != "" {
		fs.host = openHostRoot(r.HostDir)
	}
	l.fss[id-1] = fs
	return fs
}

// Inode returns inode id, building what it links to on first use.
func (l *Loader) Inode(id int) (*Inode, error) {
	if id == 0 {
		return nil, nil
	}
	l.init()
	if id > len(l.inodes) {
		return nil, fmt.Errorf("vfs: bad inode reference %d", id)
	}
	if n := l.inodes[id-1]; n != nil {
		return n, nil
	}
	r := &l.Img.Inodes[id-1]
	if r.Ext > 0 {
		n := l.Ext(r.Ext)
		if n == nil {
			return nil, fmt.Errorf("vfs: no inode for %d", r.Ext)
		}
		l.inodes[id-1] = n
		return n, nil
	}
	n := &Inode{
		Ino: r.Ino, Mode: r.Mode, UID: r.UID, GID: r.GID, Rdev: r.Rdev, Nlink: r.Nlink,
		Atime: r.Atime, Mtime: r.Mtime, Ctime: r.Ctime,
		loaded: r.Loaded, Target: r.Target, Host: r.Host, Xattr: r.Xattr, SelfLink: r.SelfLink,
		host: hostState{r.HostMtime, r.HostSize}, hostMode: r.HostMode, gone: r.Gone,
	}
	l.inodes[id-1] = n
	n.FS = l.FS(r.FS)
	var err error
	if n.Data, err = l.Data(r.Data); err != nil {
		return nil, err
	}
	if h, ok := n.Data.(*HostData); ok && h.private && h.fs == nil {
		h.fs = n.FS
		if h.f != nil {
			n.FS.track(h)
		}
	} else if ok && !h.private {
		h.root = n.FS.host
	}
	if m, ok := n.Data.(*MemData); ok && n.FS != nil && n.FS.Limit > 0 {
		m.fs = n.FS // counts toward the size of its tmpfs again
	}
	if n.FS != nil && r.FS > 0 && l.Img.FSs[r.FS-1].Root == id {
		n.FS.Root = n
	}
	if n.Parent, err = l.Inode(r.Parent); err != nil {
		return nil, err
	}
	if n.Mounted, err = l.Inode(r.Mounted); err != nil {
		return nil, err
	}
	if r.Children != nil || n.IsDir() {
		n.children = make(map[string]*Inode, len(r.Children))
		for k, c := range r.Children {
			if n.children[k], err = l.Inode(c); err != nil {
				return nil, err
			}
		}
	}
	return n, nil
}

// Data returns file contents id.
func (l *Loader) Data(id int) (Data, error) {
	if id == 0 {
		return nil, nil
	}
	l.init()
	if d := l.datas[id-1]; d != nil {
		return d, nil
	}
	r := l.Img.Datas[id-1]
	var d Data
	switch r.Kind {
	case DataMem:
		m := &MemData{}
		for _, c := range r.Mem {
			b, err := l.Blob(c.Off, c.N)
			if err != nil {
				return nil, err
			}
			m.WriteAt(b, c.At)
		}
		m.size = r.N
		d = m
	case DataBlob:
		f, ok := l.Layers[r.Layer]
		if !ok {
			return nil, fmt.Errorf("vfs: layer %s is not open", r.Layer)
		}
		d = &BlobData{R: f, Off: r.Off, N: r.N, Layer: r.LayerID}
	case DataHost:
		h := &HostData{Path: r.Path, size: r.Size, unlinked: r.Unlinked}
		h.touched.Store(r.Touched)
		if r.Private {
			// Files of the writable layer are opened on first use, like
			// those of a container that starts again; only unlinked ones,
			// which have no name to the guest, must be open.
			h.private = true
			if r.Unlinked {
				f, err := openHost(r.Path, os.O_RDWR)
				if err != nil {
					return nil, err
				}
				h.f, h.writable = f, true
			}
		}
		d = h
	default:
		return nil, fmt.Errorf("vfs: bad file data kind %d", r.Kind)
	}
	l.datas[id-1] = d
	return d, nil
}
