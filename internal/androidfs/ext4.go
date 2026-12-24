package androidfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"
)

const ext4Magic = 0xEF53

var errUnknownFS = errors.New("androidfs: neither ext4 nor EROFS")

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func le64(b []byte) uint64 { return binary.LittleEndian.Uint64(b) }

// Features of ext4 that change how it is read.
const (
	ext4IncompatFiletype   = 0x2
	ext4IncompatExtents    = 0x40
	ext4Incompat64bit      = 0x80
	ext4IncompatInlineData = 0x8000
	ext4IncompatSupported  = 0x2 | 0x40 | 0x80 | 0x200 /* flex_bg */ | 0x8000 | 0x10000 /* large dir */ | 0x2000 /* csum seed */

	ext4FlagExtents = 0x80000
	ext4FlagInline  = 0x10000000
)

// Ext4 is a read-only ext4 file system.
type Ext4 struct {
	r          io.ReaderAt
	bs         int64
	inodeSize  int64
	perGroup   uint32
	descSize   int64
	descStart  int64
	incompat   uint32
	inodeCount uint32
}

// OpenExt4 reads the superblock of an ext4 image.
func OpenExt4(r io.ReaderAt) (*Ext4, error) {
	sb := make([]byte, 1024)
	if _, err := r.ReadAt(sb, 1024); err != nil {
		return nil, err
	}
	if le16(sb[56:]) != ext4Magic {
		return nil, errors.New("ext4: bad magic")
	}
	f := &Ext4{
		r: r, bs: 1024 << le32(sb[24:]), perGroup: le32(sb[40:]), incompat: le32(sb[96:]),
		inodeSize: 128, descSize: 32, inodeCount: le32(sb[0:]),
	}
	if le32(sb[76:]) >= 1 { // dynamic revision
		f.inodeSize = int64(le16(sb[88:]))
	}
	if f.incompat&^ext4IncompatSupported != 0 {
		return nil, fmt.Errorf("ext4: unsupported features %#x", f.incompat&^ext4IncompatSupported)
	}
	if f.incompat&ext4Incompat64bit != 0 {
		f.descSize = int64(le16(sb[254:]))
	}
	first := int64(le32(sb[20:])) // s_first_data_block
	f.descStart = (first + 1) * f.bs
	return f, nil
}

type ext4Inode struct {
	raw   []byte
	flags uint32
}

// inode reads inode ino.
func (f *Ext4) inode(ino uint32) (*Node, error) {
	if ino == 0 || ino > f.inodeCount {
		return nil, fmt.Errorf("ext4: inode %d out of range", ino)
	}
	g, idx := int64((ino-1)/f.perGroup), int64((ino-1)%f.perGroup)
	d := make([]byte, f.descSize)
	if _, err := f.r.ReadAt(d, f.descStart+g*f.descSize); err != nil {
		return nil, err
	}
	table := int64(le32(d[8:]))
	if f.descSize >= 64 {
		table |= int64(le32(d[0x28:])) << 32
	}
	raw := make([]byte, f.inodeSize)
	if _, err := f.r.ReadAt(raw, table*f.bs+idx*f.inodeSize); err != nil {
		return nil, err
	}
	mode := uint32(le16(raw[0:]))
	n := &Node{
		Ino:   uint64(ino),
		Mode:  modeFromUnix(mode),
		UID:   uint32(le16(raw[2:])) | uint32(le16(raw[120:]))<<16,
		GID:   uint32(le16(raw[24:])) | uint32(le16(raw[122:]))<<16,
		Size:  int64(le32(raw[4:])) | int64(le32(raw[108:]))<<32,
		Mtime: time.Unix(int64(int32(le32(raw[16:]))), 0),
	}
	in := &ext4Inode{raw: raw, flags: le32(raw[32:])}
	n.impl = in
	xa, err := f.xattrs(raw)
	if err != nil {
		return nil, fmt.Errorf("ext4: inode %d: %w", ino, err)
	}
	n.Xattrs = xa
	switch mode & 0o170000 {
	case 0o120000:
		if in.flags&(ext4FlagExtents|ext4FlagInline) == 0 && n.Size < 60 {
			n.Link = string(raw[40 : 40+n.Size]) // a fast symlink, in i_block
		} else {
			b, err := f.readAll(n)
			if err != nil {
				return nil, err
			}
			n.Link = string(b)
		}
	case 0o020000, 0o060000:
		// i_block[0] (old encoding) or i_block[1] (new encoding).
		if old := le32(raw[40:]); old != 0 {
			n.Rdev = uint64(old>>8&0xff)<<8 | uint64(old&0xff)
		} else {
			nw := le32(raw[44:])
			maj, mnr := uint64(nw>>8&0xfff), uint64(nw&0xff|nw>>12&0xfff00)
			n.Rdev = maj<<8 | mnr&0xff | (mnr&^0xff)<<12
		}
	}
	return n, nil
}

// xattrs reads the extended attributes in the inode and in its block.
func (f *Ext4) xattrs(raw []byte) (map[string][]byte, error) {
	var m map[string][]byte
	add := func(entries, values []byte) error {
		for i := 0; i+16 <= len(entries); {
			e := entries[i:]
			nameLen, index := int(e[0]), e[1]
			if nameLen == 0 && index == 0 && le16(e[2:]) == 0 && le32(e[4:]) == 0 {
				break // the end
			}
			voff, vinum, vsize := int(le16(e[2:])), le32(e[4:]), int(le32(e[8:]))
			if 16+nameLen > len(e) {
				return errors.New("bad xattr entry")
			}
			name := xattrPrefixes[index] + string(e[16:16+nameLen])
			if vinum != 0 {
				return errors.New("xattr in an inode (ea_inode) is not supported")
			}
			if voff+vsize > len(values) {
				return errors.New("xattr value out of range")
			}
			if m == nil {
				m = map[string][]byte{}
			}
			m[name] = bytes.Clone(values[voff : voff+vsize])
			i += (16 + nameLen + 3) &^ 3
		}
		return nil
	}
	if len(raw) > 128 {
		extra := int(le16(raw[128:]))
		at := 128 + extra
		if at+4 <= len(raw) && le32(raw[at:]) == 0xEA020000 {
			body := raw[at+4:]
			if err := add(body, body); err != nil {
				return nil, err
			}
		}
	}
	if blk := int64(le32(raw[104:])) | int64(le16(raw[118:]))<<32; blk != 0 {
		b := make([]byte, f.bs)
		if _, err := f.r.ReadAt(b, blk*f.bs); err != nil {
			return nil, err
		}
		if le32(b) != 0xEA020000 {
			return nil, errors.New("bad xattr block")
		}
		if err := add(b[32:], b); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// extent maps logical blocks [lblk, lblk+n) to physical ones from pblk; a
// physical block of 0 (unwritten, or a hole) reads as zeros.
type extent struct {
	lblk, n, pblk int64
}

// extents lists a file's extents in logical order.
func (f *Ext4) extents(in *ext4Inode) ([]extent, error) {
	if in.flags&ext4FlagExtents != 0 {
		var out []extent
		if err := f.extentNode(in.raw[40:100], &out, 0); err != nil {
			return nil, err
		}
		sort.Slice(out, func(i, j int) bool { return out[i].lblk < out[j].lblk })
		return out, nil
	}
	return f.blockMap(in.raw[40:100])
}

func (f *Ext4) extentNode(b []byte, out *[]extent, depth int) error {
	if le16(b) != 0xF30A || depth > 8 {
		return errors.New("ext4: bad extent header")
	}
	n, d := int(le16(b[2:])), int(le16(b[6:]))
	for i := 0; i < n; i++ {
		e := b[12+12*i:]
		if len(e) < 12 {
			return errors.New("ext4: extent entries out of range")
		}
		if d == 0 {
			l := int64(le16(e[4:]))
			p := int64(le16(e[6:]))<<32 | int64(le32(e[8:]))
			if l > 32768 { // unwritten: reads as zeros
				l, p = l-32768, 0
			}
			*out = append(*out, extent{int64(le32(e[0:])), l, p})
			continue
		}
		leaf := int64(le32(e[4:])) | int64(le16(e[8:]))<<32
		blk := make([]byte, f.bs)
		if _, err := f.r.ReadAt(blk, leaf*f.bs); err != nil {
			return err
		}
		if err := f.extentNode(blk, out, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// blockMap lists the blocks of a file of the old block map (ext2/3).
func (f *Ext4) blockMap(iblock []byte) ([]extent, error) {
	var out []extent
	lblk := int64(0)
	add := func(p int64) {
		if p != 0 && len(out) > 0 {
			if l := &out[len(out)-1]; l.pblk != 0 && l.pblk+l.n == p && l.lblk+l.n == lblk {
				l.n++
				lblk++
				return
			}
		}
		out = append(out, extent{lblk, 1, p})
		lblk++
	}
	per := f.bs / 4
	var ind func(blk int64, level int) error
	ind = func(blk int64, level int) error {
		if blk == 0 {
			skip := per
			for i := 1; i < level; i++ {
				skip *= per
			}
			lblk += skip
			return nil
		}
		b := make([]byte, f.bs)
		if _, err := f.r.ReadAt(b, blk*f.bs); err != nil {
			return err
		}
		for i := int64(0); i < per; i++ {
			p := int64(le32(b[4*i:]))
			if level == 1 {
				add(p)
			} else if err := ind(p, level-1); err != nil {
				return err
			}
		}
		return nil
	}
	for i := 0; i < 12; i++ {
		add(int64(le32(iblock[4*i:])))
	}
	for level := 1; level <= 3; level++ {
		if err := ind(int64(le32(iblock[4*(11+level):])), level); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ext4File reads a file through its extents.
type ext4File struct {
	f    *Ext4
	exts []extent
	size int64
}

func (r *ext4File) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.size {
		return 0, io.EOF
	}
	want := len(p)
	if int64(want) > r.size-off {
		p = p[:r.size-off]
	}
	clear(p)
	bs := r.f.bs
	i := sort.Search(len(r.exts), func(i int) bool { return (r.exts[i].lblk+r.exts[i].n)*bs > off })
	for ; i < len(r.exts); i++ {
		e := r.exts[i]
		start, end := e.lblk*bs, (e.lblk+e.n)*bs
		if start >= off+int64(len(p)) {
			break
		}
		lo, hi := max(start, off), min(end, off+int64(len(p)))
		if e.pblk == 0 {
			continue
		}
		if _, err := r.f.r.ReadAt(p[lo-off:hi-off], e.pblk*bs+(lo-start)); err != nil && err != io.EOF {
			return 0, err
		}
	}
	if len(p) < want {
		return len(p), io.EOF
	}
	return len(p), nil
}

func (f *Ext4) open(n *Node) (io.ReaderAt, error) {
	in := n.impl.(*ext4Inode)
	if in.flags&ext4FlagInline != 0 {
		b, err := f.inlineData(n, in)
		if err != nil {
			return nil, err
		}
		return bytes.NewReader(b), nil
	}
	exts, err := f.extents(in)
	if err != nil {
		return nil, err
	}
	return &ext4File{f: f, exts: exts, size: n.Size}, nil
}

// inlineData is the contents of a file kept in its inode: i_block, then the
// system.data xattr.
func (f *Ext4) inlineData(n *Node, in *ext4Inode) ([]byte, error) {
	b := append([]byte(nil), in.raw[40:100]...)
	b = append(b, n.Xattrs["system.data"]...)
	if int64(len(b)) < n.Size {
		return nil, errors.New("ext4: inline data shorter than the file")
	}
	return b[:n.Size], nil
}

func (f *Ext4) readAll(n *Node) ([]byte, error) {
	r, err := f.open(n)
	if err != nil {
		return nil, err
	}
	b := make([]byte, n.Size)
	if _, err := r.ReadAt(b, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return b, nil
}

// Root is inode 2.
func (f *Ext4) Root() (*Node, error) { return f.inode(2) }

// Open reads a regular file.
func (f *Ext4) Open(n *Node) (io.ReaderAt, error) { return f.open(n) }

// ReadDir lists a directory.
func (f *Ext4) ReadDir(dir *Node) ([]DirEntry, error) {
	b, err := f.readAll(dir)
	if err != nil {
		return nil, err
	}
	in := dir.impl.(*ext4Inode)
	if in.flags&ext4FlagInline != 0 {
		// An inline directory: the parent's inode, then entries.
		b = b[4:]
	}
	var ents []DirEntry
	for i := 0; i+8 <= len(b); {
		ino, recLen, nameLen := le32(b[i:]), int(le16(b[i+4:])), int(b[i+6])
		if f.incompat&ext4IncompatFiletype == 0 {
			nameLen |= int(b[i+7]) << 8
		}
		if recLen < 8 || i+recLen > len(b) {
			if in.flags&ext4FlagInline != 0 {
				break
			}
			return nil, fmt.Errorf("ext4: inode %d: bad directory entry at %d", dir.Ino, i)
		}
		if ino != 0 && 8+nameLen <= recLen {
			name := string(b[i+8 : i+8+nameLen])
			if name != "." && name != ".." {
				n, err := f.inode(ino)
				if err != nil {
					return nil, err
				}
				ents = append(ents, DirEntry{name, n})
			}
		}
		i += recLen
	}
	return ents, nil
}

func sortEntries(e []DirEntry) { sort.Slice(e, func(i, j int) bool { return e[i].Name < e[j].Name }) }
