package vm

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/cfunc"
)

// The footprint of a macOS process (phys_footprint, which Activity Monitor
// shows) counts a written page once for each address space that maps it, and
// the guest's is one of them. So guest RAM that this process has written too
// (a file or a system call's result copied in, a page zeroed for reuse)
// counts twice. Mapping the committed RAM onto itself again gives it new
// entries without pages: a page then counts once, in the guest's address
// space, until this process touches it again. The memory stays the same for
// both, and the system swaps the entries at once, so other threads that use
// guest memory meanwhile just fault their pages in again.
//
// The remap is used only if a self test passes, and BACON_REMAP_RAM=0 turns it
// off. A page that only this process has used no longer counts until it
// touches it again. Guest RAM holds few of those: pages are allocated for the guest,
// which keeps them in its address space until the chunk is released.

const remapPeriod = 5 * time.Second // how often Activity Monitor updates by default

var (
	machVMRemap  = cfunc.New("", "mach_vm_remap")
	machVMRegion = cfunc.New("", "mach_vm_region_recurse")
	machTaskSelf = cfunc.New("", "mach_task_self_") // a variable
)

const (
	vmFlagsAnywhere  = 0x1
	vmFlagsOverwrite = 0x4000
	vmInheritCopy    = 1
	vmProtRW         = 3
)

// taskSelf returns mach_task_self(), a macro that reads mach_task_self_.
var taskSelf = sync.OnceValue(func() uintptr {
	var p *uint32
	*(*uintptr)(unsafe.Pointer(&p)) = machTaskSelf.Addr()
	return uintptr(*p)
})

// remapOff is set when remapping must not be used: BACON_REMAP_RAM=0, the
// self test failed, or a remap went wrong.
var remapOff atomic.Bool

// remapUsable reports whether remapping is enabled and works here; it runs
// remapSelfTest once.
var remapUsable = sync.OnceValue(func() bool {
	if os.Getenv("BACON_REMAP_RAM") == "0" {
		remapOff.Store(true)
		return false
	}
	if err := remapSelfTest(); err != nil {
		remapOff.Store(true)
		if os.Getenv("BACON_DEBUG") != "" {
			fmt.Fprintln(os.Stderr, "bacon: not remapping guest RAM:", err)
		}
		return false
	}
	return true
})

// remap maps [addr, addr+size) onto itself, sharing its memory.
func remap(addr uintptr, size uint64) error {
	to := uint64(addr)
	var cur, max int32
	r, _ := machVMRemap.Call(taskSelf(), uintptr(unsafe.Pointer(&to)), uintptr(size), 0, vmFlagsOverwrite,
		taskSelf(), addr, 0, uintptr(unsafe.Pointer(&cur)), uintptr(unsafe.Pointer(&max)), vmInheritCopy)
	switch {
	case int32(r) != 0:
		return fmt.Errorf("mach_vm_remap: %#x", int32(r))
	case to != uint64(addr):
		return fmt.Errorf("mach_vm_remap moved %#x to %#x", addr, to)
	case cur&vmProtRW != vmProtRW:
		return fmt.Errorf("mach_vm_remap left protection %#x", cur)
	}
	return nil
}

// region is what mach_vm_region_recurse reports of a map entry
// (vm_region_submap_info_64, packed to 4 bytes).
type region struct {
	start, end  uint64
	shadowDepth uint16
	shareMode   uint8
	submap      bool
	userWired   uint16
	objectID    uint32
}

const (
	smShared        = 4
	smTrueShared    = 5
	smSharedAliased = 7
)

// regions returns the map entries that overlap [addr, addr+size).
func regions(addr uintptr, size uint64) ([]region, error) {
	var rs []region
	for at := uint64(addr); at < uint64(addr)+size; {
		start, n, depth := at, uint64(0), uint32(0)
		var info [17]uint32
		count := uint32(len(info))
		r, _ := machVMRegion.Call(taskSelf(), uintptr(unsafe.Pointer(&start)), uintptr(unsafe.Pointer(&n)),
			uintptr(unsafe.Pointer(&depth)), uintptr(unsafe.Pointer(&info[0])), uintptr(unsafe.Pointer(&count)))
		if int32(r) != 0 {
			return nil, fmt.Errorf("mach_vm_region_recurse at %#x: %#x", at, int32(r))
		}
		if start > at {
			return nil, fmt.Errorf("nothing mapped at %#x", at)
		}
		rs = append(rs, region{
			start: start, end: start + n,
			shadowDepth: uint16(info[11]), shareMode: uint8(info[11] >> 24),
			submap: info[12] != 0, objectID: info[14], userWired: uint16(info[15]),
		})
		at = start + n
	}
	return rs, nil
}

// shareable says why remapping [addr, addr+size) might not keep its memory
// shared with the guest. The system copies on the remap, even when asked to
// share, what is copy on write (after a fork) or shadowed, and it may for an
// entry that the range cuts; it waits for wired memory.
func shareable(addr uintptr, size uint64) ([]region, error) {
	rs, err := regions(addr, size)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		switch {
		case r.start < uint64(addr) || r.end > uint64(addr)+size:
			return nil, fmt.Errorf("entry %#x-%#x crosses the range", r.start, r.end)
		case r.submap, r.shadowDepth != 0, r.userWired != 0:
			return nil, fmt.Errorf("entry %#x-%#x: submap %v, shadow depth %d, wired %d", r.start, r.end, r.submap, r.shadowDepth, r.userWired)
		case r.shareMode != smShared && r.shareMode != smTrueShared && r.shareMode != smSharedAliased:
			return nil, fmt.Errorf("entry %#x-%#x: share mode %d", r.start, r.end, r.shareMode)
		}
	}
	return rs, nil
}

// remapShared remaps [addr, addr+size) if shareable allows it, and checks
// that its entries still hold the same memory objects. It reports whether
// it remapped; an error means that the memory may no longer be shared.
func remapShared(addr uintptr, size uint64) (bool, error) {
	before, err := shareable(addr, size)
	if err != nil {
		if os.Getenv("BACON_DEBUG") != "" {
			fmt.Fprintln(os.Stderr, "bacon: not remapping guest RAM here:", err)
		}
		return false, nil
	}
	if err := remap(addr, size); err != nil {
		return false, err
	}
	after, err := regions(addr, size)
	if err != nil {
		return false, err
	}
	if len(after) != len(before) {
		return false, fmt.Errorf("remap changed %d entries into %d", len(before), len(after))
	}
	for i := range after {
		if b, a := before[i], after[i]; a.start != b.start || a.end != b.end || a.objectID != b.objectID {
			return false, fmt.Errorf("remap changed entry %#x-%#x (object %#x) into %#x-%#x (object %#x)",
				b.start, b.end, b.objectID, a.start, a.end, a.objectID)
		}
	}
	return true, nil
}

// bytesAt returns the n bytes at addr.
func bytesAt(addr uintptr, n int) []byte {
	var p *byte
	*(*uintptr)(unsafe.Pointer(&p)) = addr
	return unsafe.Slice(p, n)
}

// remapSelfTest checks what remapRAM relies on, with a second mapping of the
// memory standing for the guest's: after the remap both still see the same
// memory, which kept its content and protection.
func remapSelfTest() error {
	const n = 64 << 10
	ps := os.Getpagesize()
	// Inaccessible pages around it keep it an entry of its own, like a
	// chunk of guest RAM: anonymous memory next to more of the same may be
	// merged into one entry.
	r, err := syscall.Mmap(-1, 0, n+2*ps, syscall.PROT_NONE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return err
	}
	defer syscall.Munmap(r)
	at := unsafe.Pointer(&r[ps])
	addr := uintptr(at)
	if err := mmapFixed(at, n, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		return err
	}
	a := bytesAt(addr, n)
	for i := range a {
		a[i] = byte(i % 251)
	}
	b, err := alias(addr, n)
	if err != nil {
		return err
	}
	defer syscall.Syscall(syscall.SYS_MUNMAP, b, n, 0)
	if ok, err := remapShared(addr, n); err != nil {
		return err
	} else if !ok {
		_, err := shareable(addr, n)
		return err
	}
	other := bytesAt(b, n)
	for i := range a {
		if a[i] != byte(i%251) || other[i] != byte(i%251) {
			return fmt.Errorf("content changed at %d", i)
		}
	}
	a[100], other[n-100] = 1, 2
	if other[100] != 1 || a[n-100] != 2 {
		return errors.New("the mappings no longer share their memory")
	}
	return nil
}

// alias maps the memory at [addr, addr+size) a second time, somewhere else,
// as Hypervisor.framework does for the guest.
func alias(addr uintptr, size uint64) (uintptr, error) {
	var b uint64
	var cur, max int32
	r, _ := machVMRemap.Call(taskSelf(), uintptr(unsafe.Pointer(&b)), uintptr(size), 0, vmFlagsAnywhere,
		taskSelf(), addr, 0, uintptr(unsafe.Pointer(&cur)), uintptr(unsafe.Pointer(&max)), vmInheritCopy)
	if int32(r) != 0 {
		return 0, fmt.Errorf("mach_vm_remap (second mapping): %#x", int32(r))
	}
	return uintptr(b), nil
}

// remapLoop remaps the RAM every remapPeriod until the machine is closed.
func (m *PhysMem) remapLoop() {
	if !remapUsable() {
		return
	}
	t := time.NewTicker(remapPeriod)
	defer t.Stop()
	for range t.C {
		if !m.remapRAM() {
			return
		}
	}
}

// remapBatch is the most chunks remapped with m.mu held: other threads wait
// for it to allocate pages.
const remapBatch = 16

// remapRAM maps the committed chunks onto themselves; it reports false once
// the machine is closed or remapping is off. Chunks that map a file are left
// alone: a private file mapping shared this way would have to be copied first.
func (m *PhysMem) remapRAM() bool {
	for i := 0; ; {
		var ok bool
		if i, ok = m.remapSome(i); !ok {
			return false
		}
		if i < 0 {
			return true
		}
	}
}

// remapSome remaps up to remapBatch committed chunks from chunk i on, and
// returns where to go on (-1 at the end).
func (m *PhysMem) remapSome(i int) (int, bool) {
	m.mu.Lock() // chunks change only with it held
	defer m.mu.Unlock()
	t := &m.chunks
	if t.closed || remapOff.Load() {
		return 0, false
	}
	plain := func(i int) bool { return !t.holes.has(i) && !t.c[i].file }
	for i < len(t.c) && !plain(i) {
		i++
	}
	if i == len(t.c) {
		return -1, true
	}
	start, size := i, uint64(0)
	for ; i < len(t.c) && i-start < remapBatch && plain(i); i++ {
		size += uint64(m.pagesIn(i)) * arm64.PageSize
	}
	addr := uintptr(m.host) + uintptr(start)*commitChunk
	if _, err := remapShared(addr, size); err != nil {
		// Not expected after the self test. Make sure that this process
		// can still write the memory, and stop.
		syscall.Mprotect(bytesAt(addr, int(size)), syscall.PROT_READ|syscall.PROT_WRITE)
		remapOff.Store(true)
		fmt.Fprintln(os.Stderr, "bacon: stopped remapping guest RAM:", err)
		return 0, false
	}
	return i, true
}
