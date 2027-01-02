package androidfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"
)

const erofsMagic = 0xE0F5E1E2

// Features of EROFS (feature_incompat) that change how it is read.
const (
	erofsZeroPadding  = 0x1 // compressed data ends a physical cluster
	erofsComprCfgs    = 0x2 // also BIG_PCLUSTER
	erofsChunkedFile  = 0x4
	erofsDeviceTable  = 0x8
	erofsZtailpacking = 0x10
	erofsFragments    = 0x20
	erofsXattrPrefix  = 0x40
	erofsSupported    = erofsZeroPadding | erofsComprCfgs | erofsChunkedFile

	erofsFlatPlain      = 0
	erofsCompressedFull = 1
	erofsFlatInline     = 2
	erofsCompressedComp = 3
	erofsChunkBased     = 4

	erofsNullAddr = 0xffffffff
)

// EROFS is a read-only EROFS file system (Linux's fs/erofs).
type EROFS struct {
	r         io.ReaderAt
	blkbits   uint
	bs        int64
	metaBlk   int64
	xattrBlk  int64
	rootNID   uint64
	incompat  uint32
	buildTime time.Time
	lz4Algs   uint16 // available_compr_algs with COMPR_CFGS
	extents   extentCache
}

// OpenEROFS reads the superblock of an EROFS image.
func OpenEROFS(r io.ReaderAt) (*EROFS, error) {
	sb := make([]byte, 128)
	if _, err := r.ReadAt(sb, 1024); err != nil {
		return nil, err
	}
	if le32(sb) != erofsMagic {
		return nil, errors.New("erofs: bad magic")
	}
	f := &EROFS{
		r: r, blkbits: uint(sb[12]), rootNID: uint64(le16(sb[14:])),
		metaBlk: int64(le32(sb[40:])), xattrBlk: int64(le32(sb[44:])), incompat: le32(sb[80:]),
		buildTime: time.Unix(int64(le64(sb[24:])), 0),
	}
	f.bs = 1 << f.blkbits
	if f.incompat&^erofsSupported != 0 {
		return nil, fmt.Errorf("erofs: unsupported features %#x", f.incompat&^erofsSupported)
	}
	if f.incompat&erofsComprCfgs != 0 {
		f.lz4Algs = le16(sb[84:])
	}
	return f, nil
}

type erofsInode struct {
	nid       uint64
	layout    int
	loc       int64 // where the inode is
	isize     int64 // its size (32 or 64)
	xsize     int64 // the size of its xattrs after it
	iu        uint32
	chunkInfo uint16
}

func (f *EROFS) read(off, n int64) ([]byte, error) {
	b := make([]byte, n)
	if _, err := f.r.ReadAt(b, off); err != nil && err != io.EOF {
		return nil, err
	}
	return b, nil
}

func (f *EROFS) inode(nid uint64) (*Node, error) {
	loc := f.metaBlk*f.bs + int64(nid)*32
	raw, err := f.read(loc, 64)
	if err != nil {
		return nil, err
	}
	format := le16(raw)
	in := &erofsInode{nid: nid, loc: loc, layout: int(format>>1) & 7, isize: 32}
	n := &Node{Ino: nid, impl: in}
	icount := int64(le16(raw[2:]))
	var mode uint32
	if format&1 != 0 { // extended
		in.isize = 64
		mode = uint32(le16(raw[4:]))
		n.Size = int64(le64(raw[8:]))
		in.iu = le32(raw[16:])
		n.UID, n.GID = le32(raw[24:]), le32(raw[28:])
		n.Mtime = time.Unix(int64(le64(raw[32:])), int64(le32(raw[40:])))
	} else {
		mode = uint32(le16(raw[4:]))
		n.Size = int64(le32(raw[8:]))
		in.iu = le32(raw[16:])
		n.UID, n.GID = uint32(le16(raw[24:])), uint32(le16(raw[26:]))
		n.Mtime = f.buildTime
	}
	in.chunkInfo = uint16(in.iu)
	n.Mode = modeFromUnix(mode)
	if icount > 0 {
		in.xsize = 12 + (icount-1)*4
		if n.Xattrs, err = f.xattrs(loc+in.isize, in.xsize); err != nil {
			return nil, fmt.Errorf("erofs: inode %d: %w", nid, err)
		}
	}
	switch mode & 0o170000 {
	case 0o120000:
		b, err := f.readAll(n)
		if err != nil {
			return nil, err
		}
		n.Link = string(b)
	case 0o020000, 0o060000:
		n.Rdev = uint64(in.iu)
	}
	return n, nil
}

// xattrs reads an inode's xattrs: the shared ones by their IDs, then its own.
func (f *EROFS) xattrs(at, size int64) (map[string][]byte, error) {
	b, err := f.read(at, size)
	if err != nil {
		return nil, err
	}
	m := map[string][]byte{}
	entry := func(e []byte) (int, error) {
		if len(e) < 4 {
			return 0, errors.New("xattr entry out of range")
		}
		nl, idx, vs := int(e[0]), e[1], int(le16(e[2:]))
		if 4+nl+vs > len(e) {
			return 0, errors.New("xattr entry out of range")
		}
		if idx&0x80 != 0 {
			return 0, errors.New("long xattr name prefixes are not supported")
		}
		m[xattrPrefixes[idx]+string(e[4:4+nl])] = bytes.Clone(e[4+nl : 4+nl+vs])
		return (4 + nl + vs + 3) &^ 3, nil
	}
	shared := int(b[4])
	for i := 0; i < shared; i++ {
		id := int64(le32(b[12+4*i:]))
		e, err := f.read(f.xattrBlk*f.bs+id*4, 4+255+65535)
		if err != nil {
			return nil, err
		}
		if _, err := entry(e); err != nil {
			return nil, err
		}
	}
	for i := 12 + 4*shared; i < len(b); {
		n, err := entry(b[i:])
		if err != nil {
			return nil, err
		}
		i += n
	}
	return m, nil
}

func (f *EROFS) readAll(n *Node) ([]byte, error) {
	r, err := f.Open(n)
	if err != nil {
		return nil, err
	}
	b := make([]byte, n.Size)
	if _, err := r.ReadAt(b, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return b, nil
}

// Root is the root directory.
func (f *EROFS) Root() (*Node, error) { return f.inode(f.rootNID) }

// ReadDir lists a directory: blocks of entries, each a nid, the offset of
// its name in the block and a type, the names after them.
func (f *EROFS) ReadDir(dir *Node) ([]DirEntry, error) {
	b, err := f.readAll(dir)
	if err != nil {
		return nil, err
	}
	var ents []DirEntry
	for start := int64(0); start < int64(len(b)); start += f.bs {
		blk := b[start:min(start+f.bs, int64(len(b)))]
		if len(blk) < 12 {
			break
		}
		count := int(le16(blk[8:])) / 12
		if count == 0 || count*12 > len(blk) {
			return nil, fmt.Errorf("erofs: inode %d: bad directory block", dir.Ino)
		}
		for i := 0; i < count; i++ {
			d := blk[12*i:]
			nid, off := le64(d), int(le16(d[8:]))
			end := len(blk)
			if i+1 < count {
				end = int(le16(blk[12*(i+1)+8:]))
			}
			if off > end || end > len(blk) {
				return nil, fmt.Errorf("erofs: inode %d: bad directory entry", dir.Ino)
			}
			name := string(bytes.TrimRight(blk[off:end], "\x00"))
			if name == "." || name == ".." {
				continue
			}
			n, err := f.inode(nid)
			if err != nil {
				return nil, err
			}
			ents = append(ents, DirEntry{name, n})
		}
	}
	return ents, nil
}

// Open reads a file by its layout.
func (f *EROFS) Open(n *Node) (io.ReaderAt, error) {
	in := n.impl.(*erofsInode)
	tail := in.loc + in.isize + in.xsize
	switch in.layout {
	case erofsFlatPlain:
		return io.NewSectionReader(f.r, int64(in.iu)*f.bs, n.Size), nil
	case erofsFlatInline:
		if n.Size == 0 {
			return bytes.NewReader(nil), nil
		}
		last := (n.Size - 1) / f.bs // the block that is inline
		var cr concatReader
		if last > 0 {
			cr.add(io.NewSectionReader(f.r, int64(in.iu)*f.bs, last*f.bs), last*f.bs)
		}
		cr.add(io.NewSectionReader(f.r, tail, n.Size-last*f.bs), n.Size-last*f.bs)
		return &cr, nil
	case erofsChunkBased:
		return f.chunked(n, in, tail)
	case erofsCompressedFull, erofsCompressedComp:
		z, err := f.decompress(n, in, tail)
		if err != nil {
			return nil, fmt.Errorf("erofs: inode %d: %w", n.Ino, err)
		}
		return z, nil
	}
	return nil, fmt.Errorf("erofs: inode %d: data layout %d", n.Ino, in.layout)
}

// chunked reads a file of chunks, each a run of blocks or a hole.
func (f *EROFS) chunked(n *Node, in *erofsInode, tail int64) (io.ReaderAt, error) {
	chunkBits := f.blkbits + uint(in.chunkInfo&0x1f)
	chunk := int64(1) << chunkBits
	count := (n.Size + chunk - 1) / chunk
	var cr concatReader
	indexes := in.chunkInfo&0x20 != 0
	at, step := tail, int64(4)
	if indexes {
		at, step = (tail+7)&^7, 8
	}
	tbl, err := f.read(at, count*step)
	if err != nil {
		return nil, err
	}
	for i := int64(0); i < count; i++ {
		var blk uint32
		if indexes {
			if le16(tbl[i*8+2:]) != 0 {
				return nil, errors.New("erofs: chunks on another device")
			}
			blk = le32(tbl[i*8+4:])
		} else {
			blk = le32(tbl[i*4:])
		}
		size := min(chunk, n.Size-i*chunk)
		if blk == erofsNullAddr {
			cr.add(zeroReader{}, size)
		} else {
			cr.add(io.NewSectionReader(f.r, int64(blk)*f.bs, size), size)
		}
	}
	return &cr, nil
}

// An lcluster of a compressed file, as fs/erofs/zmap.c reads it.
type lcluster struct {
	typ       int // 0 plain, 1 head1, 2 nonhead, 3 head2
	clusterof int64
	pblk      int64
	cblks     int64 // with BIG_PCLUSTER, on the nonhead after a head
	delta0    int64
}

const (
	lcPlain   = 0
	lcHead1   = 1
	lcNonhead = 2
	lcHead2   = 3

	liD0CblkCnt = 1 << 11

	adviseCompacted2B = 0x1
	adviseBigPcl1     = 0x2
	adviseBigPcl2     = 0x4
	adviseInlinePcl   = 0x8
	adviseInterlaced  = 0x10
	adviseFragment    = 0x20
)

// decompress opens a compressed file: its lclusters' indexes give the
// extents, each a physical cluster decompressed (or stored) when read.
func (f *EROFS) decompress(n *Node, in *erofsInode, tail int64) (*erofsCompressed, error) {
	hpos := (tail + 7) &^ 7
	h, err := f.read(hpos, 8)
	if err != nil {
		return nil, err
	}
	advise, algs, cbits := le16(h[4:]), h[6], h[7]
	if advise&(adviseInlinePcl|adviseFragment|adviseInterlaced) != 0 {
		return nil, fmt.Errorf("compression advise %#x is not supported", advise)
	}
	lbits := f.blkbits + uint(cbits&7)
	lsize := int64(1) << lbits
	total := (n.Size + f.bs - 1) >> f.blkbits // erofs_iblks: lclusters to index
	if lbits != f.blkbits {
		total = (n.Size + lsize - 1) >> lbits
	}
	ebase := hpos + 8 // compacted indexes follow the map header
	if in.layout == erofsCompressedFull {
		ebase += 8 // and full ones a slot later (Z_EROFS_FULL_INDEX_ALIGN)
	}
	big := advise&adviseBigPcl1 != 0
	load := func(lcn int64) (lcluster, error) {
		if in.layout == erofsCompressedFull {
			e, err := f.read(ebase+lcn*8, 8)
			if err != nil {
				return lcluster{}, err
			}
			l := lcluster{typ: int(le16(e) & 3), clusterof: int64(le16(e[2:]))}
			if l.typ == lcNonhead {
				d0 := int64(le16(e[4:]))
				if d0&liD0CblkCnt != 0 && big {
					l.cblks, l.delta0 = d0&^liD0CblkCnt, 1
				} else {
					l.delta0 = d0
				}
			} else {
				l.pblk = int64(le32(e[4:]))
			}
			return l, nil
		}
		return f.compactLcluster(ebase, lcn, total, lbits, advise)
	}
	type ext struct {
		start, pblk, cblks int64
		typ                int
	}
	var exts []ext
	for lcn := int64(0); lcn < total; lcn++ {
		l, err := load(lcn)
		if err != nil {
			return nil, err
		}
		switch l.typ {
		case lcNonhead:
			if l.cblks != 0 && len(exts) > 0 {
				exts[len(exts)-1].cblks = l.cblks
			}
		default:
			exts = append(exts, ext{start: lcn<<lbits + l.clusterof, pblk: l.pblk, cblks: 1, typ: l.typ})
		}
	}
	z := &erofsCompressed{f: f, size: n.Size, algs: algs}
	for i, e := range exts {
		end := n.Size
		if i+1 < len(exts) {
			end = exts[i+1].start
		}
		if end > n.Size {
			end = n.Size
		}
		if e.start >= end {
			continue
		}
		z.exts = append(z.exts, zext{start: e.start, end: end, pblk: e.pblk, cblks: e.cblks, typ: e.typ})
	}
	return z, nil
}

// erofsCompressed reads a compressed file an extent at a time, decompressed
// when read. Whole files decompressed at the open stayed in memory as long
// as the file could be read: for the APEXes that apexd mounts, 200 MB of
// bacon's heap, beside the guest's page cache of the same pages.
type erofsCompressed struct {
	f    *EROFS
	size int64
	algs uint8
	exts []zext // by start
}

// zext is an extent: [start, end) of the file from the physical cluster at
// block pblk, of cblks blocks.
type zext struct {
	start, end, pblk, cblks int64
	typ                     int
}

func (z *erofsCompressed) ReadAt(p []byte, off int64) (int, error) {
	if off >= z.size {
		return 0, io.EOF
	}
	n := 0
	i := sort.Search(len(z.exts), func(i int) bool { return z.exts[i].end > off })
	for n < len(p) && off < z.size {
		if i >= len(z.exts) || z.exts[i].start > off {
			// No extent: a hole, zeros up to the next.
			next := z.size
			if i < len(z.exts) {
				next = z.exts[i].start
			}
			k := min(int64(len(p)-n), next-off)
			clear(p[n : n+int(k)])
			n, off = n+int(k), off+k
			continue
		}
		e := &z.exts[i]
		b, err := z.f.extent(z, e)
		if err != nil {
			return n, err
		}
		k := copy(p[n:], b[off-e.start:])
		n, off = n+k, off+int64(k)
		i++
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// extentCacheSize is how many bytes of decompressed extents an EROFS keeps,
// for reads of parts of one (the guest reads pages, extents are larger).
const extentCacheSize = 4 << 20

type extentKey struct {
	z *erofsCompressed
	i int64 // start
}

type extentCache struct {
	mu    sync.Mutex
	m     map[extentKey][]byte
	order []extentKey // oldest first
	bytes int
}

// extent returns e of z decompressed, from the cache if it is there.
func (f *EROFS) extent(z *erofsCompressed, e *zext) ([]byte, error) {
	c := &f.extents
	k := extentKey{z, e.start}
	c.mu.Lock()
	b, ok := c.m[k]
	c.mu.Unlock()
	if ok {
		return b, nil
	}
	b, err := f.decodeExtent(z, e)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[extentKey][]byte{}
	}
	if _, ok := c.m[k]; !ok {
		c.m[k] = b
		c.order = append(c.order, k)
		c.bytes += len(b)
		for c.bytes > extentCacheSize && len(c.order) > 1 {
			old := c.order[0]
			c.order = c.order[1:]
			c.bytes -= len(c.m[old])
			delete(c.m, old)
		}
	}
	return b, nil
}

func (f *EROFS) decodeExtent(z *erofsCompressed, e *zext) ([]byte, error) {
	src, err := f.read(e.pblk*f.bs, e.cblks*f.bs)
	if err != nil {
		return nil, err
	}
	dst := make([]byte, e.end-e.start)
	if e.typ == lcPlain {
		copy(dst, src)
		return dst, nil
	}
	alg := z.algs & 15
	if e.typ == lcHead2 {
		alg = z.algs >> 4
	}
	if alg != 0 {
		return nil, fmt.Errorf("compression algorithm %d is not supported (only LZ4)", alg)
	}
	if f.incompat&erofsZeroPadding != 0 {
		src = bytes.TrimLeft(src, "\x00") // the data ends the cluster
	}
	got, err := lz4Decode(dst, src)
	if err != nil {
		return nil, fmt.Errorf("extent at %d: %w", e.start, err)
	}
	if got != len(dst) {
		return nil, fmt.Errorf("extent at %d: %d bytes of %d", e.start, got, len(dst))
	}
	return dst, nil
}

// compactLcluster decodes lcluster lcn of compacted indexes: packs of 2
// (4 bytes each) or 16 (2 bytes each) lclusters, each pack ending with the
// physical block of its first head (unpack_compacted_index).
func (f *EROFS) compactLcluster(ebase, lcn, total int64, lbits uint, advise uint16) (lcluster, error) {
	initial4 := (32 - ebase%32) / 4
	if initial4 == 8 {
		initial4 = 0
	}
	var compacted2 int64
	if advise&adviseCompacted2B != 0 && initial4 < total {
		compacted2 = (total - initial4) / 16 * 16
	}
	pos, shift, rel := ebase, uint(2), lcn
	if rel < initial4 {
		shift = 2
	} else {
		pos += initial4 * 4
		rel -= initial4
		if rel < compacted2 {
			shift = 1
		} else {
			pos += compacted2 * 2
			rel -= compacted2
			shift = 2
		}
	}
	pos += rel << shift
	var vcnt int64
	switch {
	case shift == 2 && lbits <= 14:
		vcnt = 2
	case shift == 1 && lbits <= 12:
		vcnt = 16
	default:
		return lcluster{}, errors.New("unsupported compacted index")
	}
	packSize := vcnt << shift
	base := pos &^ (packSize - 1)
	pack, err := f.read(base, packSize)
	if err != nil {
		return lcluster{}, err
	}
	big := advise&adviseBigPcl1 != 0
	lobits := max(lbits, 12) // ilog2(Z_EROFS_LI_D0_CBLKCNT) + 1
	encodebits := ((packSize - 4) * 8) / vcnt
	decode := func(i int64) (int64, int) {
		p := encodebits * i
		var v uint32
		for k := int64(0); k < 4 && p/8+k < int64(len(pack)); k++ {
			v |= uint32(pack[p/8+k]) << (8 * k)
		}
		v >>= p & 7
		return int64(v & (1<<lobits - 1)), int(v>>lobits) & 3
	}
	i := (pos - base) >> shift
	lo, typ := decode(i)
	l := lcluster{typ: typ}
	if typ == lcNonhead {
		l.clusterof = 1 << lbits
		if lo&liD0CblkCnt != 0 {
			if !big {
				return l, errors.New("compressed block count without big pclusters")
			}
			l.cblks, l.delta0 = lo&^liD0CblkCnt, 1
			return l, nil
		}
		l.delta0 = lo
		return l, nil
	}
	l.clusterof = lo
	var nblk int64
	if !big {
		nblk = 1
		for i > 0 {
			i--
			lo, t := decode(i)
			if t == lcNonhead {
				i -= lo
			}
			if i >= 0 {
				nblk++
			}
		}
	} else {
		for i > 0 {
			i--
			lo, t := decode(i)
			if t == lcNonhead {
				if lo&liD0CblkCnt != 0 {
					i--
					nblk += lo &^ liD0CblkCnt
					continue
				}
				if lo <= 1 {
					return l, errors.New("corrupt big pcluster index")
				}
				i -= lo - 2
				continue
			}
			nblk++
		}
	}
	l.pblk = int64(le32(pack[packSize-4:])) + nblk
	return l, nil
}
