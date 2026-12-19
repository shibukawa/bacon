package arm64

import (
	"sync"
	"unsafe"
)

// ctr reads CTR_EL0, which Linux lets user mode read (or emulates).
func ctr() uint64

// syncICache cleans the data cache to the point of unification over
// [start, end) and invalidates the instruction cache there, in lines of
// dline and iline bytes; skip bit 0 leaves out the clean (IDC), bit 1 the
// invalidate (DIC).
func syncICache(start, end, dline, iline, skip uintptr)

var cacheInfo = sync.OnceValues(func() (uint64, uint64) {
	c := ctr()
	return c, 4 << (c >> 16 & 0xF) // DminLine
})

// SyncICache makes code that was written at [p, p+n) through this
// process's mapping fetched as written through any other, in any process,
// on any core (the D-cache cleaned to the point of unification and the
// I-cache invalidated there, as Linux's __flush_icache_range). It does
// nothing where the hardware does it (CTR_EL0.IDC and DIC).
func SyncICache(p unsafe.Pointer, n uintptr) {
	c, dline := cacheInfo()
	iline := uintptr(4 << (c & 0xF)) // IminLine
	skip := uintptr(c >> 28 & 1)     // IDC
	skip |= uintptr(c>>29&1) << 1    // DIC
	if skip == 3 || n == 0 {
		return
	}
	start := uintptr(p)
	syncICache(start, start+n, uintptr(dline), iline, skip)
}
