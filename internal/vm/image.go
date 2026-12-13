//go:build windows

package vm

import (
	"errors"
	"fmt"
	"io"
	"unsafe"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/pcache"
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
}

// ImageFileImage is one file of the in-container page cache.
type ImageFileImage struct {
	ID      uint64
	Pages   map[uint64]uint64
	Gen     uint64
	Private bool
}

// SharedPageImage is a page of the cross-container page cache that the
// saved memory refers to.
type SharedPageImage struct {
	PA   uint64
	Key  pcache.Key
	Refs int
	Data []byte // in case the cache cannot provide the page again
}

// Save writes the contents of guest RAM to w and returns its description.
// Nothing may change guest memory meanwhile (the guest threads are stopped).
// Host windows (GPU memory) cannot be saved.
func (m *PhysMem) Save(w io.Writer) (*MemImage, error) {
	m.windows.mu.RLock()
	nwin := len(m.windows.list)
	m.windows.mu.RUnlock()
	if nwin > 0 {
		return nil, errors.New("vm: guest memory maps host windows (GPU); it cannot be saved")
	}
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	img := &MemImage{
		Size: m.Size, ImgPages: m.imgPages, ImgHits: m.imgHits,
	}
	for i := range m.chunks.c {
		if c := &m.chunks.c[i]; c.used > 0 {
			img.Chunks = append(img.Chunks, uint32(i))
			img.File = append(img.File, c.owner == m.chunks.file)
			img.Ref = append(img.Ref, m.ref[i*chunkPages:][:m.pagesIn(i)]...)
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
			img.Shared = append(img.Shared, SharedPageImage{
				PA: s.base + uint64(i)*pcache.PageSize, Key: s.c.KeyOf(i), Refs: n,
				Data: append([]byte(nil), s.c.Page(i)...),
			})
		}
	}
	for _, i := range img.Chunks {
		if _, err := w.Write(m.chunkBytes(int(i))); err != nil {
			return nil, err
		}
	}
	return img, nil
}

func (m *PhysMem) chunkBytes(i int) []byte {
	return unsafe.Slice((*byte)(unsafe.Add(m.host, i*commitChunk)), m.pagesIn(i)*arm64.PageSize)
}

// Load fills fresh guest RAM from r as saved by Save. It returns the pages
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
	m.mu.Unlock()
	m.imgMu.Unlock()

	moved := map[uint64]uint64{}
	for _, sp := range img.Shared {
		data := sp.Data
		load := func(b []byte) { copy(b, data) }
		if pa, ok := m.SharedGet(sp.Key, load); ok {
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
		copy(m.Page(pa), data)
		m.mu.Lock()
		m.ref[(pa-m.Base)>>arm64.PageShift] = uint32(max(sp.Refs, 1))
		m.mu.Unlock()
		moved[sp.PA] = pa
	}
	return moved, nil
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
	ref := img.Ref
	for k, c := range img.Chunks {
		i := int(c)
		if t.holes.has(i) {
			if err := m.commit(i); err != nil {
				return err
			}
		}
		if _, err := io.ReadFull(r, m.chunkBytes(i)); err != nil {
			return err
		}
		ch, n := &t.c[i], m.pagesIn(i)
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
		t.empty.clear(i)
		if ch.used < n {
			t.setPartly(i)
		}
	}
	return nil
}
