package mm

import (
	"sort"

	"github.com/shibukawa/bacon/internal/pt"
)

// Zero sweep: pages of private anonymous memory that hold only zeros are
// given back and mapped to the zero page, as Linux's KSM does with
// use_zero_pages. Most of them were never written: faults fill in the pages
// after the one written (anonAhead) and small new mappings (Prefault) so as
// not to leave the VM for each, and an idle Android keeps some 200 MB of
// them. A read finds zeros still; a write copies the zero page (and
// flushes the other vCPUs' TLBs).
//
// Read faults do not map the zero page, as Linux's do: memory that is read
// and then written (a calloc'd array, a region mapped again) would fault
// twice and flush each time, which backends without a hypervisor pay
// dearly for. What stays zero is swept later anyway.
//
// It takes two steps, since a vCPU may write a page while it is checked:
// ProtectZero makes the pages that look zero read-only, the caller waits
// until every vCPU of the address space has left the guest (and so will
// flush its TLB), and DropZero checks them again, now that no one can
// write them, and swaps those still zero for the zero page. The caller then
// releases the pages as after any unmapping (ReleasePendingAt).

// ProtectZero returns the pages of private writable anonymous memory that
// zero reports hold only zeros (virtual and physical address), for
// DropZero. Those that are writable, and so this address space's alone, it
// makes read-only; the others, copy on write after a fork (zygote's heap,
// that Android's apps share), no one can write already.
func (as *AddressSpace) ProtectZero(zero func(pa uint64) bool) []uint64 {
	if as.inBlocks() {
		return nil
	}
	z, ok := as.basePhys().(zeroPager)
	if !ok {
		return nil
	}
	zpa, ok := z.ZeroPage()
	if !ok {
		return nil
	}
	var cand []uint64
	// A slice at a time, so that the program's faults (and lmkd's reads of
	// its /proc files) do not wait for all of it.
	for addr := uint64(0); ; {
		as.mu.Lock()
		if as.released.Load() {
			as.mu.Unlock()
			return nil
		}
		i := sort.Search(len(as.vmas), func(i int) bool { return as.vmas[i].End > addr })
		for i < len(as.vmas) && (as.vmas[i].File != nil || as.vmas[i].Shared != nil || as.vmas[i].Prot&PROT_WRITE == 0) {
			i++
		}
		if i == len(as.vmas) {
			as.mu.Unlock()
			return cand
		}
		v := as.vmas[i]
		start := max(addr, v.Start)
		end := min(v.End, start+zeroSlice)
		lo, hi := uint64(0), uint64(0)
		as.tables.Update(start, end, func(va, d uint64) uint64 {
			pa := pt.OA(d)
			if d&pt.SwShared != 0 || pa == zpa || !zero(pa) {
				return d
			}
			if !pt.Writable(d) {
				// Copy on write (shared with a fork), or read-only already.
				cand = append(cand, va, pa)
				return d
			}
			if as.phys.RefCount(pa) != 1 {
				return d
			}
			cand = append(cand, va, pa)
			if lo == hi {
				lo = va
			}
			hi = va + PageSize
			return pt.MakeReadOnly(d)
		})
		if lo < hi {
			as.invalidate(lo, hi)
		}
		as.mu.Unlock()
		addr = end
	}
}

// zeroSlice is how much of an address space ProtectZero looks at in one go.
const zeroSlice = 1024 * PageSize

// DropZero maps the zero page in place of the pages of cand (from
// ProtectZero) that are still as ProtectZero left them and hold only zeros,
// queues them to be freed, and makes the others writable again. It returns
// how many it dropped.
func (as *AddressSpace) DropZero(cand []uint64, zero func(pa uint64) bool) int {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.released.Load() || len(cand) == 0 {
		return 0
	}
	zpa, _ := as.basePhys().(zeroPager).ZeroPage()
	n := 0
	lo, hi := uint64(UserTop), uint64(0)
	for i := 0; i+1 < len(cand); i += 2 {
		va, pa := cand[i], cand[i+1]
		d := as.tables.Lookup(va)
		v := as.find(va)
		// A fault, mprotect or munmap since changed it: leave it. Being
		// read-only, it cannot have changed; after a fork (copy on write)
		// the others keep it.
		if !pt.Present(d) || pt.OA(d) != pa || pt.Writable(d) || d&pt.SwShared != 0 ||
			v == nil || v.File != nil || v.Shared != nil || v.Prot&PROT_WRITE == 0 {
			continue
		}
		prot := toArmProt(v.Prot)
		if !zero(pa) {
			// Written after all (by bacon, CopyOut): widening needs no
			// flush. A page of a fork's stays read-only.
			if d&pt.SwCOW == 0 && as.phys.RefCount(pa) == 1 {
				as.tables.Set(va, pt.PTE(pa, prot))
			}
			continue
		}
		as.phys.Ref(zpa)
		as.tables.Set(va, pt.PTE(zpa, prot&^pt.ProtWrite))
		as.deferFree(pa)
		lo, hi = min(lo, va), max(hi, va+PageSize)
		n++
	}
	if lo < hi {
		// Stale entries may still read the old page (zeros too) until the
		// vCPUs flush; it is freed only after that.
		as.invalidate(lo, hi)
	}
	return n
}
