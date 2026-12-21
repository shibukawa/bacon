// Package layerfile reads and writes the files of an image store's layers.
//
// A layer is the bytes of its uncompressed tar (what its diff ID is the
// digest of). The file holds them in blocks of BlockSize bytes, each
// compressed on its own, so that any range can be read without reading
// what comes before it:
//
//	header   magic (8), method (1), log2 of the block size (1), zero (6)
//	blocks   one after another; a block as long as its contents is stored
//	         as it is (it did not shrink)
//	headers  a second copy of the headers of the tar (see below)
//	index    the length of each block in the file (uint32, little endian)
//	footer   where the headers and the index start (8 each), the size of
//	         the tar (8), magic (8)
//
// Offsets everywhere else (vfs.BlobData, the shared page cache, saved
// trees) are those of the tar, whatever the file looks like. The method is
// misa77 (see codec.go for why).
//
// Listing a tar reads a header of 512 bytes before each file and skips the
// file, which would uncompress nearly every block of the layer each time a
// container starts. So the headers are in the file once more, together:
// chunks of up to 64 KB (the length of the chunk and of its compressed form,
// uint32 each, then that form), each made of records (offset in the tar,
// uint64; length, uint32; the bytes). Read takes what it can from there;
// ReadAt, which reads the files, never does. Check tells whether the two
// agree.
package layerfile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
)

const (
	// BlockSize is the size of the blocks new files have.
	BlockSize = 1 << blockShift

	blockShift = 16
	headerSize = 16
	footerSize = 32
	// metaChunk is the most a chunk of headers holds, and metaBody the
	// longest entry that counts as one (the names and attributes that pax
	// and GNU tar put in entries of their own).
	metaChunk = 64 << 10
	metaBody  = 16 << 10
	recHeader = 12
	// maxShift bounds the block size of files read (s2 blocks hold 4 MB).
	minShift, maxShift = 12, 22

	// slots is how many uncompressed blocks an open file keeps.
	slots = 4
)

var (
	magic       = [8]byte{0, 'b', 'a', 'c', 'o', 'n', 'L', 1}
	footerMagic = [8]byte{'b', 'a', 'c', 'o', 'n', 'L', 'i', 1}
)

var errCorrupt = errors.New("layerfile: corrupt layer file")

// File is an open layer: a read-only view of its tar.
type File struct {
	f    *os.File
	size int64

	shift       uint
	offs        []int64 // where each block starts in the file, and the end of the last
	meta0, meta int64   // the copy of the headers, and where it ends
	cache       [slots]slot

	r *Reader // of Read and Seek
}

// slot holds one uncompressed block.
type slot struct {
	mu    sync.Mutex
	block int64 // which one, plus one
	buf   []byte
	comp  []byte
}

// Open opens the layer file at path.
func Open(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	l, err := open(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return l, nil
}

func open(f *os.File) (*File, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	l := &File{f: f, size: fi.Size()}
	var h [headerSize]byte
	if n, _ := f.ReadAt(h[:], 0); n < headerSize || [8]byte(h[:8]) != magic {
		return nil, errors.New("layerfile: not a layer file")
	}
	if h[8] != methodMisa77 {
		return nil, fmt.Errorf("layerfile: unknown compression method %d", h[8])
	}
	l.shift = uint(h[9])
	if l.shift < minShift || l.shift > maxShift || fi.Size() < headerSize+footerSize {
		return nil, errCorrupt
	}
	var ft [footerSize]byte
	if _, err := f.ReadAt(ft[:], fi.Size()-footerSize); err != nil {
		return nil, err
	}
	if [8]byte(ft[24:]) != footerMagic {
		return nil, errCorrupt
	}
	metaOff := int64(binary.LittleEndian.Uint64(ft[0:]))
	indexOff := int64(binary.LittleEndian.Uint64(ft[8:]))
	l.size = int64(binary.LittleEndian.Uint64(ft[16:]))
	indexLen := fi.Size() - footerSize - indexOff
	// The index must be the rest of the file: sizes a file claims are not
	// believed further than the file is long.
	if l.size < 0 || metaOff < headerSize || indexOff < metaOff || indexLen < 0 || indexLen%4 != 0 {
		return nil, errCorrupt
	}
	bs := int64(1) << l.shift
	n := indexLen / 4
	if l.size > n*bs || l.size <= (n-1)*bs {
		return nil, errCorrupt
	}
	idx := make([]byte, indexLen)
	if _, err := f.ReadAt(idx, indexOff); err != nil && (err != io.EOF || indexLen > 0) {
		return nil, err
	}
	l.offs = make([]int64, n+1)
	off := int64(headerSize)
	for i := int64(0); i < n; i++ {
		l.offs[i] = off
		c := int64(binary.LittleEndian.Uint32(idx[4*i:]))
		if c == 0 || c > l.rawLen(i) {
			return nil, errCorrupt
		}
		off += c
	}
	if off != metaOff {
		return nil, errCorrupt
	}
	l.offs[n] = off
	l.meta0, l.meta = metaOff, indexOff
	l.r = l.NewReader()
	return l, nil
}

// rawLen is the length of the contents of block i.
func (l *File) rawLen(i int64) int64 {
	return min(int64(1)<<l.shift, l.size-i<<l.shift)
}

// Size is the size of the tar.
func (l *File) Size() int64 { return l.size }

// Name is the path the file was opened with.
func (l *File) Name() string { return l.f.Name() }

// Close closes the file.
func (l *File) Close() error { return l.f.Close() }

// ReadAt reads the tar at off. It may be called from many goroutines.
func (l *File) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("layerfile: negative offset")
	}
	n := 0
	for len(p) > 0 {
		if off >= l.size {
			return n, io.EOF
		}
		i := off >> l.shift
		in := off - i<<l.shift // within the block
		m := int(min(int64(len(p)), l.rawLen(i)-in))
		if err := l.readBlock(i, in, p[:m]); err != nil {
			return n, err
		}
		n, off, p = n+m, off+int64(m), p[m:]
	}
	return n, nil
}

// readBlock fills p with the contents of block i from in on.
func (l *File) readBlock(i, in int64, p []byte) error {
	start, raw := l.offs[i], l.rawLen(i)
	clen := l.offs[i+1] - start
	if clen == raw { // stored as it is
		_, err := l.f.ReadAt(p, start+in)
		return eofIsCorrupt(err)
	}
	s := &l.cache[i%slots]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.block != i+1 {
		s.block = 0
		if s.buf == nil {
			s.buf = make([]byte, 1<<l.shift)
			s.comp = make([]byte, 1<<l.shift)
		}
		comp := s.comp[:clen]
		if _, err := l.f.ReadAt(comp, start); err != nil {
			return eofIsCorrupt(err)
		}
		// Whole blocks go straight to where they are wanted.
		dst := s.buf[:raw]
		if int64(len(p)) == raw {
			dst = p
		}
		if !decode(dst, comp) {
			return errCorrupt
		}
		if int64(len(p)) == raw {
			return nil
		}
		s.block = i + 1
	}
	copy(p, s.buf[in:raw])
	return nil
}

func eofIsCorrupt(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return errCorrupt
	}
	return err
}

// Read reads the tar from where the last Read or Seek left off. One reader
// at a time may use these; others take a NewReader.
func (l *File) Read(p []byte) (int, error) { return l.r.Read(p) }

// Seek sets where the next Read starts.
func (l *File) Seek(off int64, whence int) (int64, error) { return l.r.Seek(off, whence) }

// ReadDone gives back the buffers of Read: a reader of the tar (archive/tar)
// stops at its end marker, before Read found the end of the records and
// gave them back on its own. A Read after it reads them again.
func (l *File) ReadDone() { l.r.ReadDone() }

// Reader reads a File from a position of its own.
type Reader struct {
	l    *File
	mu   sync.Mutex
	pos  int64
	meta metaReader
}

// NewReader returns a reader of the tar from its start.
func (l *File) NewReader() *Reader {
	return &Reader{l: l, meta: metaReader{f: l.f, start: l.meta0, end: l.meta, next: l.meta0}}
}

// ReadAt is that of the File.
func (r *Reader) ReadAt(p []byte, off int64) (int, error) { return r.l.ReadAt(p, off) }

// Read reads the tar from where the last Read or Seek left off.
func (r *Reader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if r.pos >= r.l.size {
		return 0, io.EOF
	}
	if b := r.meta.at(r.pos); b != nil {
		n := copy(p, b)
		r.pos += int64(n)
		return n, nil
	}
	n, err := r.l.ReadAt(p, r.pos)
	r.pos += int64(n)
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

// ReadDone is that of the File.
func (r *Reader) ReadDone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := &r.meta
	m.next, m.chunk, m.rec, m.off, m.lo, m.eof, m.buf = m.start, nil, nil, 0, 0, false, nil
}

// Seek sets where the next Read starts.
func (r *Reader) Seek(off int64, whence int) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch whence {
	case io.SeekCurrent:
		off += r.pos
	case io.SeekEnd:
		off += r.l.size
	}
	if off < 0 {
		return 0, errors.New("layerfile: negative position")
	}
	r.pos = off
	return off, nil
}

// Size returns the size of the tar of the layer file at path.
func Size(path string) (int64, error) {
	l, err := Open(path)
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.size, nil
}

// Writer writes a layer file from its tar.
type Writer struct {
	w     io.Writer
	c     codec
	batch []byte   // blocks to compress, the last being filled
	outs  [][]byte // room for them compressed
	lens  []byte   // the index
	off   int64    // of the file
	size  int64    // of the tar in the file
	err   error
	meta  metaWriter
}

// NewWriter returns a Writer of a layer file to w, which must be empty.
// Close completes the file.
func NewWriter(w io.Writer) *Writer {
	// Blocks are compressed several at once: a pull or a build waits for
	// this, and it is the slow side of what makes reading fast.
	n := min(runtime.GOMAXPROCS(0), 16)
	lw := &Writer{w: w, c: writeCodec}
	lw.batch = make([]byte, 0, n<<lw.c.shift)
	lw.meta.c = lw.c
	h := [headerSize]byte{8: methodMisa77, 9: byte(lw.c.shift)}
	copy(h[:], magic[:])
	lw.put(h[:])
	return lw
}

func (w *Writer) put(p []byte) {
	if w.err != nil {
		return
	}
	n, err := w.w.Write(p)
	w.off += int64(n)
	w.err = err
}

// Write adds p to the tar.
func (w *Writer) Write(p []byte) (int, error) {
	n := len(p)
	w.meta.write(p)
	for len(p) > 0 && w.err == nil {
		m := copy(w.batch[len(w.batch):cap(w.batch)], p)
		w.batch, p = w.batch[:len(w.batch)+m], p[m:]
		if len(w.batch) == cap(w.batch) {
			w.flush()
		}
	}
	if w.err != nil {
		return 0, w.err
	}
	return n, nil
}

// flush writes the blocks of the batch.
func (w *Writer) flush() {
	bs := 1 << w.c.shift
	n := (len(w.batch) + bs - 1) / bs
	for len(w.outs) < n {
		w.outs = append(w.outs, nil)
	}
	block := func(i int) []byte { return w.batch[i*bs : min(len(w.batch), (i+1)*bs)] }
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.outs[i] = w.c.encode(w.outs[i][:cap(w.outs[i])], block(i))
		}()
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		b, out := block(i), w.outs[i]
		if len(out) == 0 || len(out) >= len(b) {
			out = b // it did not shrink
		}
		w.lens = binary.LittleEndian.AppendUint32(w.lens, uint32(len(out)))
		w.size += int64(len(b))
		w.put(out)
	}
	w.batch = w.batch[:0]
}

// Size is the size of the tar written so far.
func (w *Writer) Size() int64 { return w.size + int64(len(w.batch)) }

// Close writes what remains, the index and the footer. It does not close
// the file.
func (w *Writer) Close() error {
	w.flush()
	var ft [footerSize]byte
	binary.LittleEndian.PutUint64(ft[0:], uint64(w.off))
	w.put(w.meta.finish())
	binary.LittleEndian.PutUint64(ft[8:], uint64(w.off))
	binary.LittleEndian.PutUint64(ft[16:], uint64(w.size))
	copy(ft[24:], footerMagic[:])
	w.put(w.lens)
	w.put(ft[:])
	return w.err
}
