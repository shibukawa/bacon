//go:build windows

package build

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/filesync"
	"github.com/tonistiigi/fsutil"
	fstypes "github.com/tonistiigi/fsutil/types"
	"google.golang.org/grpc/metadata"

	"github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

// localOpt selects the files of a build context to transfer.
type localOpt struct {
	name                      string
	include, exclude, follows []string
}

// packetStream carries fsutil packets to and from the sender of a context.
type packetStream interface {
	SendMsg(m any) error
	RecvMsg(m any) error
}

// contextSource opens transfers of named build contexts.
type contextSource interface {
	open(ctx context.Context, opt localOpt) (packetStream, error)
	// sharedKey identifies the client's directory across builds.
	sharedKey() string
}

// ---- contexts of a docker/buildx client ----

type sessionSource struct{ c session.Caller }

func (s sessionSource) sharedKey() string { return s.c.SharedKey() }

func (s sessionSource) open(ctx context.Context, opt localOpt) (packetStream, error) {
	if !s.c.Supports(session.MethodURL(filesync.FileSync_ServiceDesc.ServiceName, "diffcopy")) {
		return nil, errors.New("no local sources enabled")
	}
	md := metadata.MD{}
	set := func(key string, vals []string) {
		if vals == nil {
			return
		}
		ascii := true
		for _, v := range vals {
			ascii = ascii && strings.IndexFunc(v, func(r rune) bool { return r > unicode.MaxASCII }) < 0
		}
		if !ascii {
			enc := make([]string, len(vals))
			for i, v := range vals {
				enc[i] = url.QueryEscape(v)
			}
			vals = enc
			md[key+"-encoded"] = []string{"1"}
		}
		md[key] = vals
	}
	set("dir-name", []string{opt.name})
	set("include-patterns", opt.include)
	set("exclude-patterns", opt.exclude)
	set("followpaths", opt.follows)
	return filesync.NewFileSyncClient(s.c.Conn()).DiffCopy(metadata.NewOutgoingContext(s.c.Context(ctx), md))
}

// ---- contexts on this host ----

// dirSource serves contexts from file systems in this process.
type dirSource struct {
	dirs map[string]fsutil.FS
	key  string
}

func (s dirSource) sharedKey() string { return s.key }

func (s dirSource) open(ctx context.Context, opt localOpt) (packetStream, error) {
	dir, ok := s.dirs[opt.name]
	if !ok {
		return nil, fmt.Errorf("no access allowed to dir %q", opt.name)
	}
	filtered, err := fsutil.NewFilterFS(dir, &fsutil.FilterOpt{
		IncludePatterns: opt.include, ExcludePatterns: opt.exclude, FollowPaths: opt.follows,
		Map: func(_ string, st *fstypes.Stat) fsutil.MapResult {
			st.Uid, st.Gid = 0, 0
			return fsutil.MapResultKeep
		},
	})
	if err != nil {
		return nil, err
	}
	a, b := make(chan *fstypes.Packet, 64), make(chan *fstypes.Packet, 64)
	done := make(chan struct{})
	far := &pipeStream{ctx: ctx, in: a, out: b}
	near := &pipeStream{ctx: ctx, in: b, out: a, peerDone: done, peer: far}
	go func() {
		defer close(done)
		far.err = fsutil.Send(ctx, far, filtered, nil)
	}()
	return near, nil
}

type pipeStream struct {
	ctx      context.Context
	in, out  chan *fstypes.Packet
	peerDone chan struct{}
	peer     *pipeStream
	err      error // result of the sender, valid once peerDone is closed
}

func (p *pipeStream) Context() context.Context { return p.ctx }

func (p *pipeStream) SendMsg(m any) error {
	pkt := m.(*fstypes.Packet).CloneVT() // the sender reuses its buffers
	select {
	case p.out <- pkt:
		return nil
	case <-p.peerDone:
		return io.EOF
	case <-p.ctx.Done():
		return context.Cause(p.ctx)
	}
}

func (p *pipeStream) RecvMsg(m any) error {
	get := func(pkt *fstypes.Packet) error {
		d := m.(*fstypes.Packet)
		d.Type, d.Stat, d.ID, d.Data = pkt.Type, pkt.Stat, pkt.ID, pkt.Data
		return nil
	}
	select {
	case pkt := <-p.in:
		return get(pkt)
	case <-p.ctx.Done():
		return context.Cause(p.ctx)
	case <-p.peerDone:
		select {
		case pkt := <-p.in: // sent before the peer finished
			return get(pkt)
		default:
		}
		if p.peer.err != nil {
			return p.peer.err
		}
		return io.EOF
	}
}

// ---- receiving ----

const (
	transferWindow = 32 << 20 // bytes buffered for out-of-order files
	transferFiles  = 100      // files requested at once
)

// receive stores a context as a layer. Files whose size and time match an
// entry in prev (the previous version of the context) are not transferred.
func (e *Engine) receive(st packetStream, prev *vfs.Inode, progress func(n int64)) (string, error) {
	recv := func() (*fstypes.Packet, error) {
		p := &fstypes.Packet{}
		if err := st.RecvMsg(p); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if p.Type == fstypes.PACKET_ERR {
			return nil, fmt.Errorf("error from sender: %s", p.Data)
		}
		return p, nil
	}
	type entry struct {
		id   uint32
		hdr  *tar.Header
		old  vfs.Data // reused contents
		need bool
	}
	var ents []*entry
	for id := uint32(0); ; id++ {
		p, err := recv()
		if err != nil {
			return "", err
		}
		if p.Type != fstypes.PACKET_STAT {
			return "", fmt.Errorf("unexpected %s packet in file list", p.Type)
		}
		if p.Stat == nil {
			break
		}
		h := statHeader(p.Stat)
		if h == nil {
			continue
		}
		ent := &entry{id: id, hdr: h}
		if h.Typeflag == tar.TypeReg && os.FileMode(p.Stat.Mode).IsRegular() {
			ent.need = true
			if prev != nil {
				n := at(prev, "/"+h.Name)
				if n != nil && n.IsReg() && n.Size() == h.Size && n.Mtime.Equal(h.ModTime) {
					ent.old, ent.need = n.Data, false
				}
			}
		}
		ents = append(ents, ent)
	}

	// Files are requested ahead, and arrive interleaved, but the layer is
	// written in order: data for the current file goes straight to the tar,
	// the rest is kept in memory.
	type incoming struct {
		size int64
		buf  bytes.Buffer
		done bool
	}
	pending := map[uint32]*incoming{}
	var outstanding int64
	var queue []*entry
	for _, ent := range ents {
		if ent.need {
			queue = append(queue, ent)
		}
	}
	request := func() error {
		for len(queue) > 0 && (len(pending) == 0 || len(pending) < transferFiles && outstanding+queue[0].hdr.Size <= transferWindow) {
			ent := queue[0]
			queue = queue[1:]
			if err := st.SendMsg(&fstypes.Packet{Type: fstypes.PACKET_REQ, ID: ent.id}); err != nil {
				return err
			}
			pending[ent.id] = &incoming{size: ent.hdr.Size}
			outstanding += ent.hdr.Size
		}
		return nil
	}
	id, _, err := e.Store.AddLayer(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		for _, ent := range ents {
			if err := tw.WriteHeader(ent.hdr); err != nil {
				return fmt.Errorf("%s: %w", ent.hdr.Name, err)
			}
			if ent.old != nil {
				if _, err := io.Copy(tw, io.NewSectionReader(ent.old, 0, ent.hdr.Size)); err != nil {
					return err
				}
			}
			if !ent.need {
				continue
			}
			if err := request(); err != nil {
				return err
			}
			cur := pending[ent.id]
			changed := func() error {
				return fmt.Errorf("%s changed while the build context was transferred", ent.hdr.Name)
			}
			written := int64(cur.buf.Len())
			if written > ent.hdr.Size {
				return changed()
			}
			if _, err := tw.Write(cur.buf.Bytes()); err != nil {
				return err
			}
			cur.buf = bytes.Buffer{}
			for !cur.done {
				p, err := recv()
				if err != nil {
					return err
				}
				if p.Type != fstypes.PACKET_DATA {
					return fmt.Errorf("unexpected %s packet", p.Type)
				}
				in := pending[p.ID]
				if in == nil || in.done {
					return fmt.Errorf("data for unknown file %d", p.ID)
				}
				progress(int64(len(p.Data)))
				switch {
				case len(p.Data) == 0:
					in.done = true
				case in == cur:
					if written += int64(len(p.Data)); written > ent.hdr.Size {
						return changed()
					}
					if _, err := tw.Write(p.Data); err != nil {
						return err
					}
				default:
					if int64(in.buf.Len()+len(p.Data)) > in.size {
						return errors.New("a file grew while the build context was transferred")
					}
					in.buf.Write(p.Data)
				}
			}
			if written != ent.hdr.Size {
				return changed()
			}
			delete(pending, ent.id)
			outstanding -= ent.hdr.Size
		}
		return tw.Close()
	})
	if err != nil {
		st.SendMsg(&fstypes.Packet{Type: fstypes.PACKET_ERR, Data: []byte(err.Error())})
		return "", err
	}
	if err := st.SendMsg(&fstypes.Packet{Type: fstypes.PACKET_FIN}); err != nil {
		return "", err
	}
	for {
		p := &fstypes.Packet{}
		if err := st.RecvMsg(p); err != nil {
			if errors.Is(err, io.EOF) {
				return id, nil
			}
			return "", err
		}
	}
}

// statHeader converts a file description; nil for unsupported types.
func statHeader(s *fstypes.Stat) *tar.Header {
	name := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(s.Path)), "/")
	if name == "" {
		return nil
	}
	m := os.FileMode(s.Mode)
	h := &tar.Header{
		Name: name, Mode: int64(unixPerm(m)), Uid: int(s.Uid), Gid: int(s.Gid),
		ModTime: time.Unix(0, s.ModTime), Format: tar.FormatPAX,
	}
	switch {
	case m.IsDir():
		h.Typeflag, h.Name = tar.TypeDir, name+"/"
	case m&os.ModeSymlink != 0:
		h.Typeflag, h.Linkname = tar.TypeSymlink, filepath.ToSlash(s.Linkname)
	case m&os.ModeNamedPipe != 0:
		h.Typeflag = tar.TypeFifo
	case m&os.ModeDevice != 0:
		h.Typeflag, h.Devmajor, h.Devminor = tar.TypeBlock, s.Devmajor, s.Devminor
		if m&os.ModeCharDevice != 0 {
			h.Typeflag = tar.TypeChar
		}
	case !m.IsRegular():
		return nil
	case s.Linkname != "": // hard link to an earlier file
		h.Typeflag, h.Linkname = tar.TypeLink, strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(s.Linkname)), "/")
	default:
		h.Typeflag, h.Size = tar.TypeReg, s.Size
	}
	if len(s.Xattrs) > 0 {
		h.PAXRecords = map[string]string{}
		for k, v := range s.Xattrs {
			h.PAXRecords["SCHILY.xattr."+k] = string(v)
		}
	}
	return h
}

// ---- vfs trees as fsutil file systems ----

// treeFS lets fsutil read a vfs tree (docker's tar contexts, local export).
type treeFS struct{ root *vfs.Inode }

func statOf(name string, n *vfs.Inode) *fstypes.Stat {
	s := &fstypes.Stat{Path: name, Mode: uint32(goMode(n.Mode)), Uid: n.UID, Gid: n.GID, ModTime: n.Mtime.UnixNano(), Xattrs: n.Xattr}
	typ := map[uint32]os.FileMode{
		linux.S_IFLNK: os.ModeSymlink, linux.S_IFIFO: os.ModeNamedPipe, linux.S_IFSOCK: os.ModeSocket,
		linux.S_IFBLK: os.ModeDevice, linux.S_IFCHR: os.ModeDevice | os.ModeCharDevice,
	}[n.Mode&linux.S_IFMT]
	s.Mode |= uint32(typ)
	switch {
	case n.IsReg():
		s.Size = n.Size()
	case n.IsSymlink():
		s.Linkname = n.Link()
	case typ&os.ModeDevice != 0:
		s.Devmajor = int64(n.Rdev>>8&0xfff | n.Rdev>>32&^0xfff)
		s.Devminor = int64(n.Rdev&0xff | n.Rdev>>12&^0xff)
	}
	return s
}

func (t treeFS) Walk(ctx context.Context, target string, fn fs.WalkDirFunc) error {
	links := map[*vfs.Inode]string{}
	var walk func(n *vfs.Inode, name string) error
	walk = func(n *vfs.Inode, name string) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		s := statOf(filepath.FromSlash(name), n)
		if n.IsReg() && n.Nlink > 1 {
			if first, ok := links[n]; ok {
				s.Linkname, s.Size = first, 0
			} else {
				links[n] = name
			}
		}
		if err := fn(filepath.FromSlash(name), &fsutil.DirEntryInfo{Stat: s}, nil); err != nil {
			if err == filepath.SkipDir && n.IsDir() {
				return nil
			}
			return err
		}
		return t.children(n, name, walk)
	}
	base := strings.Trim(path.Clean("/"+filepath.ToSlash(target)), "/")
	n := at(t.root, base)
	if n == nil {
		return pathErr("walk", target, linux.ENOENT)
	}
	var err error
	if base == "" {
		err = t.children(n, "", walk) // the root itself is not reported
	} else {
		err = walk(n, base)
	}
	if err == filepath.SkipDir || err == filepath.SkipAll {
		return nil
	}
	return err
}

func (t treeFS) children(n *vfs.Inode, name string, walk func(*vfs.Inode, string) error) error {
	if !n.IsDir() {
		return nil
	}
	for _, c := range n.Names() {
		if err := walk(n.Child(c), path.Join(name, c)); err != nil {
			if err == filepath.SkipDir {
				return nil // from a file: skip the rest of the directory
			}
			return err
		}
	}
	return nil
}

func (t treeFS) Open(p string) (io.ReadCloser, error) {
	n := at(t.root, filepath.ToSlash(p))
	if n == nil {
		return nil, pathErr("open", p, linux.ENOENT)
	}
	if n.Data == nil {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	return io.NopCloser(io.NewSectionReader(n.Data, 0, n.Size())), nil
}
