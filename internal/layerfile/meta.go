package layerfile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// metaWriter picks the headers out of a tar as it is written. It need not
// find them all, or only them: what it keeps is a copy of bytes of the tar,
// whatever they are, and what it misses is read from the blocks.
type metaWriter struct {
	c    codec
	off  int64 // of the tar
	hdr  []byte
	skip int64 // of a file, to pass over
	take int64 // after that, to keep: its end, or an entry that is kept whole
	lost bool  // not a tar, or one this does not follow

	chunk []byte // records
	last  int    // where the last record starts in chunk, if it can grow
	out   []byte // finished chunks
}

func (m *metaWriter) write(p []byte) {
	for len(p) > 0 && !m.lost {
		switch {
		case m.skip > 0:
			n := int(min(m.skip, int64(len(p))))
			m.skip, m.off, p = m.skip-int64(n), m.off+int64(n), p[n:]
		case m.take > 0:
			n := int(min(m.take, int64(len(p))))
			m.add(m.off, p[:n])
			m.take, m.off, p = m.take-int64(n), m.off+int64(n), p[n:]
		default:
			if m.hdr == nil {
				m.hdr = make([]byte, 0, 512)
			}
			n := copy(m.hdr[len(m.hdr):512], p)
			m.hdr, p = m.hdr[:len(m.hdr)+n], p[n:]
			if len(m.hdr) == 512 {
				m.header(m.hdr)
				m.off += 512
				m.hdr = m.hdr[:0]
			}
		}
	}
}

// header takes the header h at m.off.
func (m *metaWriter) header(h []byte) {
	if bytes.Count(h, []byte{0}) == 512 { // the end of the archive
		m.add(m.off, h)
		return
	}
	size, ok := tarNumber(h[124:136])
	if sum, ok2 := tarNumber(h[148:156]); !ok || !ok2 || size < 0 || sum != tarChecksum(h) {
		m.lost = true
		return
	}
	m.add(m.off, h)
	body := (size + 511) &^ 511
	switch h[156] {
	case 'x', 'g', 'L', 'K':
		if body <= metaBody {
			m.take = body
			return
		}
	}
	if size > 0 {
		// archive/tar passes over a file by seeking to its last byte, and
		// reads that and the padding.
		m.skip, m.take = size-1, body-size+1
	}
}

// tarNumber reads a numeric field of a tar header.
func tarNumber(b []byte) (int64, bool) {
	if b[0]&0x80 != 0 { // binary
		var n int64
		for i, c := range b {
			if i == 0 {
				c &= 0x7f
			}
			if n>>55 != 0 {
				return 0, false
			}
			n = n<<8 | int64(c)
		}
		return n, true
	}
	b = bytes.Trim(b, " \x00")
	var n int64
	for _, c := range b {
		if c < '0' || c > '7' {
			return 0, false
		}
		n = n<<3 | int64(c-'0')
	}
	return n, true
}

func tarChecksum(h []byte) int64 {
	var n int64
	for i, c := range h {
		if i >= 148 && i < 156 {
			c = ' '
		}
		n += int64(c)
	}
	return n
}

// add records that the tar has b at off.
func (m *metaWriter) add(off int64, b []byte) {
	for len(b) > 0 {
		if m.chunk != nil && m.last >= 0 {
			// Next to the last record: one record.
			r := m.chunk[m.last:]
			roff, rlen := int64(binary.LittleEndian.Uint64(r)), int(binary.LittleEndian.Uint32(r[8:]))
			if n := min(len(b), metaChunk-len(m.chunk)); roff+int64(rlen) == off && n > 0 {
				binary.LittleEndian.PutUint32(r[8:], uint32(rlen+n))
				m.chunk = append(m.chunk, b[:n]...)
				off, b = off+int64(n), b[n:]
				continue
			}
		}
		if m.chunk == nil {
			m.chunk = make([]byte, 0, metaChunk)
		}
		if metaChunk-len(m.chunk) <= recHeader {
			m.flush()
		}
		m.last = len(m.chunk)
		m.chunk = binary.LittleEndian.AppendUint64(m.chunk, uint64(off))
		m.chunk = binary.LittleEndian.AppendUint32(m.chunk, 0)
	}
}

func (m *metaWriter) flush() {
	if len(m.chunk) > 0 {
		c := m.c.encode(nil, m.chunk)
		if len(c) == 0 || len(c) >= len(m.chunk) {
			c = m.chunk
		}
		m.out = binary.LittleEndian.AppendUint32(m.out, uint32(len(m.chunk)))
		m.out = binary.LittleEndian.AppendUint32(m.out, uint32(len(c)))
		m.out = append(m.out, c...)
	}
	m.chunk, m.last = m.chunk[:0], -1
}

// finish returns the section of the file.
func (m *metaWriter) finish() []byte {
	m.flush()
	return m.out
}

// metaReader reads the records in order, as listing the tar asks for them.
type metaReader struct {
	f                *os.File
	start, end, next int64 // the section, and where the next chunk is

	chunk []byte // the records not yet passed
	lo    int64  // where the record before the one at hand ended
	off   int64  // of the record at hand
	rec   []byte
	buf   []byte
	eof   bool
	bad   bool
}

// at returns bytes of the tar from pos on, or nil if the records do not
// have them. Going forward costs nothing more than the records passed;
// going back before the last record passed starts over.
func (m *metaReader) at(pos int64) []byte {
	if m.bad || m.start == m.end {
		return nil
	}
	if pos < m.lo {
		m.next, m.chunk, m.rec, m.off, m.lo, m.eof = m.start, nil, nil, 0, 0, false
	}
	for !m.eof && pos >= m.off+int64(len(m.rec)) {
		m.lo = m.off + int64(len(m.rec))
		if !m.record() {
			return nil
		}
	}
	if m.eof || pos < m.off {
		return nil
	}
	return m.rec[pos-m.off:]
}

// record moves to the next record, and reports whether there is one.
func (m *metaReader) record() bool {
	if len(m.chunk) == 0 {
		if m.next >= m.end {
			// All read. Seek may start over: nothing is kept meanwhile.
			m.eof, m.rec, m.buf = true, nil, nil
			return false
		}
		var h [8]byte
		if _, err := m.f.ReadAt(h[:], m.next); err != nil {
			return m.fail()
		}
		raw, clen := int64(binary.LittleEndian.Uint32(h[:])), int64(binary.LittleEndian.Uint32(h[4:]))
		if raw == 0 || raw > metaChunk || clen > raw || m.next+8+clen > m.end {
			return m.fail()
		}
		if m.buf == nil {
			m.buf = make([]byte, 2*metaChunk)
		}
		// Like a block: as long as its contents, it is stored as it is.
		out, comp := m.buf[:raw], m.buf[metaChunk:metaChunk+clen]
		if clen == raw {
			comp = out
		}
		if _, err := m.f.ReadAt(comp, m.next+8); err != nil {
			return m.fail()
		}
		if clen != raw && !decode(out, comp) {
			return m.fail()
		}
		m.chunk, m.next = out, m.next+8+clen
	}
	if len(m.chunk) < recHeader {
		return m.fail()
	}
	off, n := int64(binary.LittleEndian.Uint64(m.chunk)), int64(binary.LittleEndian.Uint32(m.chunk[8:]))
	// In order, so that at never goes back within the section.
	if n == 0 || n > int64(len(m.chunk)-recHeader) || off < m.lo {
		return m.fail()
	}
	m.off, m.rec, m.chunk = off, m.chunk[recHeader:recHeader+n], m.chunk[recHeader+n:]
	return true
}

func (m *metaReader) fail() bool {
	m.bad, m.rec, m.chunk, m.buf = true, nil, nil, nil
	return false
}

// Check writes the tar to w from the blocks alone, which is what a digest
// of the layer must cover, and reports an error unless the second copy of
// the headers says the same as the blocks. A file from someone who is not
// trusted is safe to use once its digest and Check are right.
func (l *File) Check(w io.Writer) error {
	if _, err := io.Copy(w, io.NewSectionReader(l, 0, l.size)); err != nil {
		return err
	}
	m := l.NewReader().meta
	buf := make([]byte, metaChunk)
	for m.start != m.end && m.record() {
		b := buf[:len(m.rec)]
		if _, err := l.ReadAt(b, m.off); err != nil || !bytes.Equal(b, m.rec) {
			return errors.New("layerfile: the headers differ from the blocks")
		}
		m.lo = m.off + int64(len(m.rec))
	}
	if m.bad {
		return errCorrupt
	}
	return nil
}
