package androidfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Super lists the partitions of a super partition (Android's dynamic
// partitions: liblp's metadata, as lpunpack reads it). A partition made of
// several extents reads as one; zero extents read as zeros.
func Super(r io.ReaderAt) ([]Partition, error) {
	le := binary.LittleEndian
	var g [64]byte
	if _, err := r.ReadAt(g[:], 4096); err != nil {
		return nil, err
	}
	if le.Uint32(g[0:]) != 0x616c4467 { // LP_METADATA_GEOMETRY_MAGIC
		return nil, errors.New("super: no LP geometry")
	}
	hoff := int64(4096 + 8192) // the first copy of the metadata, slot 0
	var h [256]byte
	if _, err := r.ReadAt(h[:], hoff); err != nil {
		return nil, err
	}
	if le.Uint32(h[0:]) != 0x414C5030 { // LP_METADATA_HEADER_MAGIC
		return nil, errors.New("super: no LP metadata header")
	}
	hsize, tsize := int64(le.Uint32(h[8:])), int64(le.Uint32(h[44:]))
	tbl := make([]byte, tsize)
	if _, err := r.ReadAt(tbl, hoff+hsize); err != nil {
		return nil, err
	}
	desc := func(i int) (off, n, size int) {
		d := h[80+12*i:]
		return int(le.Uint32(d[0:])), int(le.Uint32(d[4:])), int(le.Uint32(d[8:]))
	}
	eo, en, es := desc(1)
	type extent struct {
		sectors      int64
		target       uint32
		data         int64
		targetSource uint32
	}
	exts := make([]extent, en)
	for i := range exts {
		e := tbl[eo+i*es:]
		exts[i] = extent{int64(le.Uint64(e[0:])), le.Uint32(e[8:]), int64(le.Uint64(e[12:])), le.Uint32(e[20:])}
	}
	po, pn, ps := desc(0)
	var parts []Partition
	for i := 0; i < pn; i++ {
		p := tbl[po+i*ps:]
		name := strings.TrimRight(string(p[:36]), "\x00")
		first, n := int(le.Uint32(p[40:])), int(le.Uint32(p[44:]))
		if first+n > len(exts) {
			return nil, fmt.Errorf("super: partition %s: extents out of range", name)
		}
		var cr concatReader
		for _, e := range exts[first : first+n] {
			size := e.sectors * 512
			switch e.target {
			case 0: // LP_TARGET_TYPE_LINEAR
				if e.targetSource != 0 {
					return nil, fmt.Errorf("super: partition %s on block device %d", name, e.targetSource)
				}
				cr.add(io.NewSectionReader(r, e.data*512, size), size)
			default: // LP_TARGET_TYPE_ZERO
				cr.add(zeroReader{}, size)
			}
		}
		parts = append(parts, Partition{Name: name, ReaderAt: &cr, Size: cr.size})
	}
	return parts, nil
}

type zeroReader struct{}

func (zeroReader) ReadAt(p []byte, off int64) (int, error) { clear(p); return len(p), nil }

// concatReader reads parts one after another.
type concatReader struct {
	parts []io.ReaderAt
	start []int64
	size  int64
}

func (c *concatReader) add(r io.ReaderAt, n int64) {
	c.parts = append(c.parts, r)
	c.start = append(c.start, c.size)
	c.size += n
}

func (c *concatReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= c.size {
		return 0, io.EOF
	}
	n := 0
	i := sort.Search(len(c.start), func(i int) bool { return i+1 == len(c.start) || c.start[i+1] > off }) // last start <= off
	for n < len(p) && i < len(c.parts) {
		end := c.size
		if i+1 < len(c.start) {
			end = c.start[i+1]
		}
		in := off + int64(n) - c.start[i]
		m := int(min(int64(len(p)-n), end-c.start[i]-in))
		if _, err := c.parts[i].ReadAt(p[n:n+m], in); err != nil && err != io.EOF {
			return n, err
		}
		n += m
		i++
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
