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
	Next     uint32   // frames ever handed out; contents of [0, Next) are saved
	Free     []uint32 // free frames below Next
	Ref      []uint32 // reference counts of [0, Next)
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
		Size: m.Size, Next: m.next,
		Free:     append([]uint32(nil), m.free...),
		Ref:      append([]uint32(nil), m.ref[:m.next]...),
		ImgPages: m.imgPages, ImgHits: m.imgHits,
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
	used := uint64(m.next) << arm64.PageShift
	const step = 4 << 20
	for off := uint64(0); off < used; off += step {
		n := min(step, used-off)
		if _, err := w.Write(unsafe.Slice((*byte)(unsafe.Add(m.host, off)), n)); err != nil {
			return nil, err
		}
	}
	return img, nil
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
	used := uint64(img.Next) << arm64.PageShift
	for m.committed < used {
		if err := m.ensureCommitted(m.committed); err != nil {
			m.mu.Unlock()
			m.imgMu.Unlock()
			return nil, err
		}
	}
	if _, err := io.ReadFull(r, unsafe.Slice((*byte)(m.host), used)); err != nil {
		m.mu.Unlock()
		m.imgMu.Unlock()
		return nil, err
	}
	if extra := uint64(m.next) << arm64.PageShift; extra > used {
		clear(unsafe.Slice((*byte)(unsafe.Add(m.host, used)), extra-used))
	}
	clear(m.ref)
	copy(m.ref, img.Ref)
	m.next = img.Next
	m.free = append([]uint32(nil), img.Free...)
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
