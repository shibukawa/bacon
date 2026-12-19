package mm

import "github.com/shibukawa/bacon/internal/pt"

// Checkpoints (container fork): guest RAM is saved and loaded at the same
// physical addresses (vm.PhysMem.Save, Load), so page tables and the pages
// of shared objects carry over as they are. Only the Go structures that
// describe them are saved here; files are referred to by numbers the
// caller assigns.

// ASImage is a saved address space.
type ASImage struct {
	ASID          uint16
	Root          uint64 // page table root (guest physical)
	Layout        Layout
	BrkStart, Brk uint64
	TLBGen        uint64
	Pending       []uint64
	VMAs          []VMAImage
	// Native is the code that was translated for the backend (SetNative),
	// to be translated again: start and length; NativeGo, the ranges of it
	// that are Go's code (the translation's GoRanges).
	Native   [2]uint64
	NativeGo [][2]uint64
}

// VMAImage is a saved mapping; File and Shared are the caller's numbers.
type VMAImage struct {
	Start, End  uint64
	Prot, Flags int
	Name        string
	Off         uint64
	File        int
	Shared      int
}

// Export saves the address space. file and shared number the mappings'
// sources.
func (as *AddressSpace) Export(file func(Backing) (int, error), shared func(*SharedObject) (int, error)) (*ASImage, error) {
	as.mu.Lock()
	defer as.mu.Unlock()
	img := &ASImage{
		ASID: as.ASID, Root: as.tables.Root, Layout: as.layout, BrkStart: as.brkStart, Brk: as.brk,
		TLBGen: as.TLBGen.Load(), Pending: append([]uint64(nil), as.pending...),
	}
	for _, v := range as.vmas {
		r := VMAImage{Start: v.Start, End: v.End, Prot: v.Prot, Flags: v.Flags, Name: v.Name, Off: v.Off}
		var err error
		if v.File != nil {
			if r.File, err = file(v.File); err != nil {
				return nil, err
			}
		}
		if v.Shared != nil {
			if r.Shared, err = shared(v.Shared); err != nil {
				return nil, err
			}
		}
		img.VMAs = append(img.VMAs, r)
	}
	return img, nil
}

// Import builds an address space saved by Export on phys, which holds the
// saved memory. moved lists pages now at other addresses (vm.PhysMem.Load);
// their mappings are changed.
func Import(phys Phys, img *ASImage, moved map[uint64]uint64, file func(int) Backing, shared func(int) *SharedObject) *AddressSpace {
	as := &AddressSpace{
		phys: phys, tables: pt.Attach(phys, img.Root, false), ASID: img.ASID, layout: img.Layout,
		align:    mmapAlign(phys),
		brkStart: img.BrkStart, brk: img.Brk, pending: append([]uint64(nil), img.Pending...),
	}
	as.TLBGen.Store(img.TLBGen)
	for _, r := range img.VMAs {
		v := &VMA{Start: r.Start, End: r.End, Prot: r.Prot, Flags: r.Flags, Name: r.Name, Off: r.Off}
		if r.File != 0 {
			v.File = file(r.File)
		}
		if r.Shared != 0 {
			v.Shared = shared(r.Shared)
			v.Shared.hold(1)
		}
		as.vmas = append(as.vmas, v)
	}
	if img.Root == 0 {
		// Released: its process ended and waits for its parent to ask. There
		// are no tables to look at.
		return as
	}
	as.tables.Range(0, UserTop, func(va, d uint64) {
		as.addRSS(1)
		if pa, ok := moved[pt.OA(d)]; ok {
			as.tables.Set(va, d-pt.OA(d)+pa)
		}
	})
	if len(moved) > 0 {
		for i, pa := range as.pending {
			if n, ok := moved[pa]; ok {
				as.pending[i] = n
			}
		}
	}
	return as
}

// SOImage is a saved shared object; its file and write-back file are the
// caller's to save.
type SOImage struct {
	Pages map[uint64]uint64
	Clean map[uint64]uint64
}

// Export saves o's pages.
func (o *SharedObject) Export() (*SOImage, Backing, FileWriter) {
	o.mu.Lock()
	defer o.mu.Unlock()
	img := &SOImage{Pages: make(map[uint64]uint64, len(o.pages)), Clean: make(map[uint64]uint64, len(o.clean))}
	for k, v := range o.pages {
		img.Pages[k] = v
	}
	for k, v := range o.clean {
		img.Clean[k] = v
	}
	return img, o.file, o.wfile
}

// ImportShared builds a shared object saved by Export on phys. Like a new one
// it is held by the caller, who must Release it.
func ImportShared(phys Phys, img *SOImage, file Backing, wfile FileWriter) *SharedObject {
	o := &SharedObject{users: 1, pages: img.Pages, clean: img.Clean, file: file, wfile: wfile, phys: phys}
	if o.pages == nil {
		o.pages = map[uint64]uint64{}
	}
	if o.clean == nil {
		o.clean = map[uint64]uint64{}
	}
	return o
}
