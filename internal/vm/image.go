package vm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/pcache"
)

// Checkpoints (container fork). Save writes guest RAM and Load puts it back
// into a new machine at the same guest physical addresses, so page tables
// and the kernel's records of physical pages stay valid. Only one partition
// per process can have memory mapped (WHP on ARM64), so the two run in
// different processes, or one after the other.

// MemImage describes saved guest RAM; the page contents are stored apart.
type MemImage struct {
	Size     uint64
	Chunks   []uint32 // the chunks that have memory, whose contents are saved
	File     []bool   // whether each of them is for pages of the file cache
	Ref      []uint32 // reference counts of all pages in them; 0: free
	Img      []ImageFileImage
	ImgPages int
	ImgHits  uint64
	Shared   []SharedPageImage // pages of the shared page cache in use
	Zero     uint64            // the zero page (PhysMem.ZeroPage); 0: none
}

// ImageFileImage is one file of the in-container page cache.
type ImageFileImage struct {
	ID      uint64
	Pages   map[uint64]uint64
	Gen     uint64
	Private bool
}

// SharedPageImage is a page of the cross-container page cache that the
// saved memory refers to. Its contents follow the pages of RAM, at Off, in
// case the cache cannot provide the page again; that is rare, since the
// saved container still uses it.
type SharedPageImage struct {
	PA   uint64
	Key  pcache.Key
	Refs int
	Off  int64
	// Pages has the references to each 4 KB page of a block, for memory
	// mapped in blocks (nil: it is a single page); Refs is their sum.
	Pages []uint32
}

// Save writes the contents of guest RAM to w and returns its description.
// Nothing may change guest memory meanwhile (the guest threads are stopped).
// Host windows (GPU memory) cannot be saved.
func (m *PhysMem) Save(w io.Writer) (*MemImage, error) {
	img, parts, unlock, err := m.saveImage()
	if err != nil {
		return nil, err
	}
	defer unlock()
	for _, p := range parts {
		if _, err := w.Write(p); err != nil {
			return nil, err
		}
	}
	return img, nil
}

// SaveAlign is what the offset of saved memory in a file should be a
// multiple of, so that Load can map every chunk from it (the largest host
// page or mapping granularity: 64 KB on Windows and some Linux systems).
const SaveAlign = 64 << 10

// saveImage describes guest RAM and returns the memory to save, in order:
// the chunks that have pages in use, then the pages of the shared cache.
// unlock must be called when they have been written.
func (m *PhysMem) saveImage() (img *MemImage, parts [][]byte, unlock func(), err error) {
	m.windows.mu.RLock()
	nwin := len(m.windows.list)
	m.windows.mu.RUnlock()
	if nwin > 0 {
		return nil, nil, nil, errors.New("vm: guest memory maps host windows (GPU); it cannot be saved")
	}
	m.imgMu.Lock()
	m.mu.Lock()
	unlock = func() {
		m.mu.Unlock()
		m.imgMu.Unlock()
	}
	img = &MemImage{
		Size: m.Size, ImgPages: m.imgPages, ImgHits: m.imgHits, Zero: m.zeroPA.Load(),
	}
	var off int64
	for i := range m.chunks.c {
		if c := &m.chunks.c[i]; c.used > 0 {
			img.Chunks = append(img.Chunks, uint32(i))
			img.File = append(img.File, c.owner == m.chunks.file)
			img.Ref = append(img.Ref, m.ref[i*chunkPages:][:m.pagesIn(i)]...)
			b := m.chunkBytes(i)
			parts = append(parts, b)
			off += int64(len(b))
		}
	}
	for id, f := range m.imgCache {
		pages := make(map[uint64]uint64, len(f.pages))
		for o, pa := range f.pages {
			pages[o] = pa
		}
		img.Img = append(img.Img, ImageFileImage{ID: id, Pages: pages, Gen: f.gen, Private: f.private})
	}
	if s := m.shared; s != nil {
		for i, n := range s.c.Held() {
			b := s.c.Page(i)
			sp := SharedPageImage{PA: s.base + uint64(i)*uint64(len(b)), Key: s.c.KeyOf(i), Refs: n, Off: off}
			if m.blocks {
				sp.Pages = make([]uint32, len(b)/pcache.PageSize)
				s.mu.Lock()
				for k := range sp.Pages {
					sp.Pages[k] = s.pages[sp.PA+uint64(k)*pcache.PageSize]
				}
				s.mu.Unlock()
			}
			img.Shared = append(img.Shared, sp)
			parts = append(parts, b)
			off += int64(len(b))
		}
	}
	return img, parts, unlock, nil
}

func (m *PhysMem) chunkBytes(i int) []byte {
	return unsafe.Slice((*byte)(unsafe.Add(m.host, i*commitChunk)), m.pagesIn(i)*arm64.PageSize)
}

// Load fills fresh guest RAM from r as saved by Save. If r is an
// io.ReaderAt as well, it reads the contents of shared pages only for those
// the cache cannot provide; if it is an io.SectionReader of a file, chunks
// are mapped from the file where the system allows (copy-on-write: pages
// are copied only when the guest writes them). It returns the pages
// that moved: pages of the shared page cache the cache now has elsewhere
// (or no longer, then they are private copies). Mappings of them must be
// changed to the new addresses.
func (m *PhysMem) Load(r io.Reader, img *MemImage) (map[uint64]uint64, error) {
	if img.Size != m.Size {
		return nil, fmt.Errorf("vm: saved memory has %d bytes of RAM, this machine %d", img.Size, m.Size)
	}
	m.imgMu.Lock()
	m.mu.Lock()
	if err := m.loadChunks(r, img); err != nil {
		m.mu.Unlock()
		m.imgMu.Unlock()
		return nil, err
	}
	m.imgCache = make(map[uint64]*imageFile, len(img.Img))
	for _, f := range img.Img {
		pages := make(map[uint64]uint64, len(f.Pages))
		for o, pa := range f.Pages {
			pages[o] = pa
		}
		m.imgCache[f.ID] = &imageFile{pages: pages, gen: f.Gen, private: f.Private}
	}
	m.imgPages, m.imgHits = img.ImgPages, img.ImgHits
	m.zeroPA.Store(img.Zero)
	m.mu.Unlock()
	m.imgMu.Unlock()

	ra, ok := r.(io.ReaderAt)
	if !ok && len(img.Shared) > 0 {
		rest, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		ra = sharedData{rest, img.Shared[0].Off}
	}
	moved := map[uint64]uint64{}
	for _, sp := range img.Shared {
		var rerr error
		read := func(b []byte) {
			if _, rerr = ra.ReadAt(b, sp.Off); rerr != nil {
				clear(b)
			}
		}
		if sp.Pages != nil {
			if err := m.loadSharedBlock(sp, read, moved); err != nil {
				return nil, err
			}
			if rerr != nil {
				return nil, fmt.Errorf("vm: saved page of the shared cache: %w", rerr)
			}
			continue
		}
		pa, ok := m.SharedGet(sp.Key, read)
		if rerr != nil {
			return nil, fmt.Errorf("vm: saved page of the shared cache: %w", rerr)
		}
		if ok {
			if i, ok := m.sharedIndex(pa); ok {
				for n := 1; n < sp.Refs; n++ {
					m.shared.c.Ref(i)
				}
			}
			if pa != sp.PA {
				moved[sp.PA] = pa
			}
			continue
		}
		// Not available from the cache: a private copy, still shared
		// copy-on-write by as many mappings.
		pa, err := m.AllocPage()
		if err != nil {
			return nil, err
		}
		if read(m.Page(pa)); rerr != nil {
			return nil, fmt.Errorf("vm: saved page of the shared cache: %w", rerr)
		}
		m.mu.Lock()
		m.ref[(pa-m.Base)>>arm64.PageShift] = uint32(max(sp.Refs, 1))
		m.mu.Unlock()
		moved[sp.PA] = pa
	}
	return moved, nil
}

// loadSharedBlock is Load for a block of the shared page cache.
func (m *PhysMem) loadSharedBlock(sp SharedPageImage, read func([]byte), moved map[uint64]uint64) error {
	if m.blocks {
		if pa, ok := m.sharedGet(sp.Key, read); ok {
			i, _ := m.sharedIndex(pa)
			for n := 1; n < sp.Refs; n++ {
				m.shared.c.Ref(i)
			}
			for k, n := range sp.Pages {
				if n == 0 {
					continue
				}
				off := uint64(k) * pcache.PageSize
				m.shared.addPage(pa+off, n)
				if pa != sp.PA {
					moved[sp.PA+off] = pa + off
				}
			}
			return nil
		}
	}
	// Private copies of the pages in use, in a block of RAM if it is mapped
	// in blocks.
	b := make([]byte, len(sp.Pages)*pcache.PageSize)
	read(b)
	var blk uint64
	if m.blocks {
		pa, err := m.AllocBlock()
		if err != nil {
			return err
		}
		blk = pa
	}
	for k, n := range sp.Pages {
		off := uint64(k) * pcache.PageSize
		pa := blk + off
		if n == 0 {
			continue
		}
		if blk == 0 {
			var err error
			if pa, err = m.AllocPage(); err != nil {
				return err
			}
		}
		copy(m.Page(pa), b[off:])
		m.mu.Lock()
		m.ref[(pa-m.Base)>>arm64.PageShift] = n
		m.mu.Unlock()
		moved[sp.PA+off] = pa
	}
	if blk != 0 {
		for k, n := range sp.Pages {
			if n == 0 {
				m.FreePage(blk + uint64(k)*pcache.PageSize)
			}
		}
	}
	return nil
}

// loadChunks replaces all pages by the saved ones. Called with m.mu held.
func (m *PhysMem) loadChunks(r io.Reader, img *MemImage) error {
	had := m.chunks.holes // what this machine has used so far
	m.initChunks()
	clear(m.ref)
	t := &m.chunks
	for i := range t.c {
		if !had.has(i) {
			t.holes.clear(i)
			t.empty.set(i)
		}
	}
	src := chunkSource(r)
	ref := img.Ref
	var pos int64
	for k, c := range img.Chunks {
		i := int(c)
		b := m.chunkBytes(i)
		switch {
		case t.holes.has(i) && src.f != nil && m.commitFile(i, src.f, src.base+pos) == nil:
		case t.holes.has(i):
			if err := m.commit(i); err != nil {
				return err
			}
			fallthrough
		default:
			if err := src.read(b, pos); err != nil {
				return err
			}
		}
		pos += int64(len(b))
		ch, n := &t.c[i], m.pagesIn(i)
		ch.zero = [chunkPages / 64]uint64{} // holds what was saved
		ch.seen, ch.trimmed = [chunkPages / 64]uint64{}, [chunkPages / 64]uint64{}
		copy(m.ref[i*chunkPages:], ref[:n])
		ref = ref[n:]
		if ch.owner = t.anon; img.File[k] {
			ch.owner = t.file
		}
		for p := range n {
			if m.ref[i*chunkPages+p] > 0 {
				ch.free[p/64] &^= 1 << (p % 64)
				ch.used++
			}
		}
		t.used += ch.used
		t.usedNow.Store(int64(t.used))
		t.empty.clear(i)
		if ch.used < n {
			t.setPartly(i)
		}
	}
	return nil
}

// savedChunks reads saved chunks in order, or at their offsets.
type savedChunks struct {
	r    io.Reader
	ra   io.ReaderAt // if r is one
	f    *os.File    // if r is a section of it, which starts at base
	base int64
}

func chunkSource(r io.Reader) savedChunks {
	s := savedChunks{r: r}
	s.ra, _ = r.(io.ReaderAt)
	if sr, ok := r.(*io.SectionReader); ok {
		if outer, base, _ := sr.Outer(); outer != nil {
			if f, ok := outer.(*os.File); ok {
				s.f, s.base = f, base
			}
		}
	}
	return s
}

func (s savedChunks) read(b []byte, off int64) error {
	if s.ra != nil {
		_, err := s.ra.ReadAt(b, off)
		return err
	}
	_, err := io.ReadFull(s.r, b)
	return err
}

// sharedData gives access by offset to the contents of shared pages when the
// saved memory was read as a stream.
type sharedData struct {
	b   []byte
	off int64 // of b[0]
}

func (d sharedData) ReadAt(p []byte, off int64) (int, error) {
	off -= d.off
	if off < 0 || off+int64(len(p)) > int64(len(d.b)) {
		return 0, io.ErrUnexpectedEOF
	}
	return copy(p, d.b[off:]), nil
}
