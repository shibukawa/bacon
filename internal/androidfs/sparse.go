package androidfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
)

const sparseMagic = 0xed26ff3a

// sparseChunk is a run of the expanded image.
type sparseChunk struct {
	out, n int64  // where it starts in the expanded image, and its length
	kind   uint16 // chunkRaw, chunkFill or chunkDontCare
	src    int64  // where a raw chunk's bytes are in the sparse file
	fill   [4]byte
}

const (
	chunkRaw      = 0xCAC1
	chunkFill     = 0xCAC2
	chunkDontCare = 0xCAC3
	chunkCRC      = 0xCAC4
)

// Sparse is an Android sparse image (simg) read as the image it expands to.
type Sparse struct {
	r      io.ReaderAt
	size   int64
	chunks []sparseChunk
}

// IsSparse tells whether r starts as a sparse image.
func IsSparse(r io.ReaderAt) bool {
	var b [4]byte
	_, err := r.ReadAt(b[:], 0)
	return err == nil && binary.LittleEndian.Uint32(b[:]) == sparseMagic
}

// OpenSparse reads the chunk table of the sparse image in r.
func OpenSparse(r io.ReaderAt) (*Sparse, error) {
	var h [28]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	if le.Uint32(h[0:]) != sparseMagic {
		return nil, errors.New("sparse: not a sparse image")
	}
	fileHdr, chunkHdr := int64(le.Uint16(h[8:])), int64(le.Uint16(h[10:]))
	blk, total, count := int64(le.Uint32(h[12:])), int64(le.Uint32(h[16:])), int(le.Uint32(h[20:]))
	if chunkHdr < 12 || blk == 0 || blk%4 != 0 {
		return nil, fmt.Errorf("sparse: bad header (chunk header %d, block %d)", chunkHdr, blk)
	}
	s := &Sparse{r: r, size: total * blk}
	at, out := fileHdr, int64(0)
	c := make([]byte, chunkHdr)
	for i := 0; i < count; i++ {
		if _, err := r.ReadAt(c, at); err != nil {
			return nil, fmt.Errorf("sparse: chunk %d: %w", i, err)
		}
		kind, n, size := le.Uint16(c[0:]), int64(le.Uint32(c[4:]))*blk, int64(le.Uint32(c[8:]))
		data := at + chunkHdr
		ch := sparseChunk{out: out, n: n, kind: kind, src: data}
		switch kind {
		case chunkRaw:
			if size-chunkHdr != n {
				return nil, fmt.Errorf("sparse: raw chunk %d: %d bytes for %d", i, size-chunkHdr, n)
			}
		case chunkFill:
			if _, err := r.ReadAt(ch.fill[:], data); err != nil {
				return nil, err
			}
		case chunkDontCare:
		case chunkCRC:
			n = 0
		default:
			return nil, fmt.Errorf("sparse: chunk %d of type %#x", i, kind)
		}
		if n > 0 {
			s.chunks = append(s.chunks, ch)
		}
		out += n
		at += size
	}
	if out != s.size {
		return nil, fmt.Errorf("sparse: chunks make %d bytes of %d", out, s.size)
	}
	return s, nil
}

// Size is the length of the expanded image.
func (s *Sparse) Size() int64 { return s.size }

// ReadAt reads the expanded image.
func (s *Sparse) ReadAt(p []byte, off int64) (int, error) {
	if off >= s.size {
		return 0, io.EOF
	}
	n := 0
	i := sort.Search(len(s.chunks), func(i int) bool { return s.chunks[i].out+s.chunks[i].n > off })
	for n < len(p) && i < len(s.chunks) {
		c := s.chunks[i]
		in := off + int64(n) - c.out
		m := int(min(int64(len(p)-n), c.n-in))
		q := p[n : n+m]
		switch c.kind {
		case chunkRaw:
			if _, err := s.r.ReadAt(q, c.src+in); err != nil {
				return n, err
			}
		case chunkFill:
			for j := range q {
				q[j] = c.fill[(in+int64(j))%4]
			}
		default:
			clear(q)
		}
		n += m
		i++
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
