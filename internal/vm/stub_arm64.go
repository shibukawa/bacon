//go:build darwin || windows || linux

package vm

import (
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
)

// The part of the stub backend that does not depend on the host OS: which
// guest memory a stub process can map and how, the rewritten copies of
// guest code, and the instructions that are interpreted instead (see
// docs/macos-without-hvf.md and docs/windows-without-whp.md). The OS's part
// (stub_darwin_arm64.go, stub_windows_arm64.go, stub_linux_arm64.go) maps
// memory into the stub and drives its thread.
//
// Memory is mapped in blocks of blockSize: 16 KB on macOS (its page) and
// Windows, 4 KB on Linux. Guest pages are 4 KB.
//
// On Linux, the stub runs guest code as it is: ptrace takes its system
// calls, and Linux lets it have TPIDR_EL0 and pages both writable and
// executable. There is no shadowCache (stubMaps.shadow is nil).

// Protections, as the stub maps memory.
const (
	protRead  = 1
	protWrite = 2
	protExec  = 4
)

// stubOS is what the OS's part of a stub does for stubMaps.
type stubOS interface {
	// mappable reports whether guest memory at block blk can be mapped in
	// the stub (where the stub's own memory or the backend's is not).
	mappable(blk uint64) bool
	// runUnmappable interprets code that is where nothing can be mapped,
	// until it reaches an address that can be (ExcReached); nil if the PC
	// is there already.
	runUnmappable(c *a64.CPU) *a64.Exception
	// regionOf tells the guest physical memory [base, end) around pa that
	// the stub can map.
	regionOf(mem *PhysMem, pa uint64) (base, end uint64, ok bool)
	// mapRAM maps that at pa to [lo, hi); mapShadow maps the copy
	// of shadowCache at off to the block blk.
	mapRAM(lo, hi, pa uint64, prot int32) error
	mapShadow(blk, off uint64, prot int32) error
	// unmapRange unmaps guest memory from [lo, hi); unmapAll, all of it.
	unmapRange(lo, hi uint64)
	unmapAll()
	protect(lo, size uint64, prot int32)
	// guestOf returns the guest address of block b of the stub, and
	// whether b is an alias (stub_xlate_darwin_arm64.go); aliasRanges adds
	// the aliases of guest ranges to them.
	guestOf(b uint64) (g uint64, alias bool)
	aliasRanges(r [][2]uint64) [][2]uint64
	// sites says where code being mapped at va is, for its svc to become
	// branches to slots (nil: they stay breakpoints).
	sites(va uint64) *fastSites
	// insnAt reads the guest's instruction at pc.
	insnAt(p *ipVP, pc uint64) (uint32, bool)
}

// stubMaps is what a stub has mapped of its owner's address space.
type stubMaps struct {
	os     stubOS
	shadow *shadowCache
	pid    int // for traces

	mapped map[uint64]int32  // block -> protection it is mapped with
	copyAt map[uint64]uint64 // block -> where in shadowCache its copy is, if mapped from one
	ramOf  map[uint64]uint64 // block -> its RAM, if mapped from it as it is
	gen    uint64            // the owner's FlushGen the mappings are up to date with
}

func (s *stubMaps) init(os stubOS, shadow *shadowCache, pid int) {
	s.os, s.shadow, s.pid = os, shadow, pid
	s.mapped, s.ramOf, s.copyAt = map[uint64]int32{}, map[uint64]uint64{}, map[uint64]uint64{}
}

// fastSites is where code being mapped is, for its svc to become branches
// to slots.
type fastSites struct {
	fw     slotter
	wins   [2]uint64
	va     uint64 // of the block
	thunks bool   // indirect branches go through the windows' thunks too (darwin's thunkFor)
}

// slotter makes the slots that svc branch to (fastWin).
type slotter interface {
	// slot returns the offset in the window of the slot for the svc at
	// site (from the window), made on first use.
	slot(site int64) (int64, bool)
}

// fastReach is how far from a window sites may be (a branch reaches 128
// MB).
const fastReach = 120 << 20

// window returns the window that code at va reaches.
func window(wins [2]uint64, va uint64) (uint64, bool) {
	for _, w := range wins {
		if w != 0 && va+fastReach > w && va < w+fastReach {
			return w, true
		}
	}
	return 0, false
}

// stubFlushRanges is how many changed ranges a flush removes one by one.
const stubFlushRanges = 16

func (s *stubMaps) flushRanges(v *VCPU, p *ipVP) {
	if len(s.mapped) == 0 {
		return
	}
	var ranges [][2]uint64
	ok := v.TLB != nil && v.TLB.Invalidated(s.gen, func(start, end uint64) {
		ranges = append(ranges, [2]uint64{start, end})
	})
	if !ok || len(ranges) > stubFlushRanges {
		s.os.unmapAll()
		return
	}
	var blocks []uint64
	ranges = s.os.aliasRanges(ranges)
	for _, r := range ranges {
		lo, hi := r[0]&^blockMask, (r[1]+blockMask)&^blockMask
		lo, hi = max(lo, stubSpan[0]), min(hi, stubSpan[1])
		if lo >= hi {
			continue
		}
		if (hi-lo)/blockSize < uint64(len(s.mapped)) {
			for b := lo; b < hi; b += blockSize {
				if _, ok := s.mapped[b]; ok {
					blocks = append(blocks, b)
				}
			}
		} else {
			for b := range s.mapped {
				if b >= lo && b < hi {
					blocks = append(blocks, b)
				}
			}
		}
	}
	slices.Sort(blocks)
	blocks = slices.Compact(blocks)
	// A block still mapped from the same RAM keeps its mapping, with the
	// protection its pages have now (after a fork, read-only): reading it
	// again costs no fault. The others go, a run of blocks at a time.
	var unmap, protect []uint64
	for _, b := range blocks {
		if prot, ok := s.remains(p, b); ok {
			if prot != s.mapped[b] {
				s.mapped[b] = prot
				protect = append(protect, b)
			}
			continue
		}
		delete(s.mapped, b)
		delete(s.ramOf, b)
		unmap = append(unmap, b)
	}
	runs(unmap, func(lo, hi uint64) { s.os.unmapRange(lo, hi) })
	runs(protect, func(lo, hi uint64) {
		for lo < hi { // runs of one protection
			prot, end := s.mapped[lo], lo+blockSize
			for end < hi && s.mapped[end] == prot {
				end += blockSize
			}
			s.os.protect(lo, end-lo, prot)
			lo = end
		}
	})
}

// remains reports whether block b, mapped from RAM as it is, still has its
// four pages there with one protection, and which.
func (s *stubMaps) remains(p *ipVP, b uint64) (int32, bool) {
	pa0, ok := s.ramOf[b]
	if !ok {
		return 0, false
	}
	g, alias := s.os.guestOf(b)
	var perm a64.Perm
	for i := uint64(0); i < blockSize/a64.PageSize; i++ {
		d := walkDesc(p.bus.mem, p.bus.root, g+i*a64.PageSize)
		pm, ok := descPerm(d)
		if alias {
			pm &^= a64.PermExec
		}
		if !ok || d&descOA != pa0+i*a64.PageSize || pm&a64.PermExec != 0 || i > 0 && pm != perm {
			return 0, false
		}
		perm = pm
	}
	if perm&a64.PermWrite != 0 {
		return protRead | protWrite, true
	}
	return protRead, true
}

// runs calls f for each run of consecutive blocks in sorted bs.
func runs(bs []uint64, f func(lo, hi uint64)) {
	for i := 0; i < len(bs); {
		j := i + 1
		for j < len(bs) && bs[j] == bs[j-1]+blockSize {
			j++
		}
		f(bs[i], bs[j-1]+blockSize)
		i = j
	}
}

// walkDesc returns the last-level descriptor of va in the guest's tables,
// or 0 if there is none.
func walkDesc(mem *PhysMem, root, va uint64) uint64 {
	table := root
	if table == 0 || va>>48 != 0 {
		return 0
	}
	for level := 0; level < 3; level++ {
		idx := va >> (39 - 9*uint(level)) & 0x1FF
		d := binary.LittleEndian.Uint64(mem.Bytes(table+idx*8, 8))
		if d&descValid == 0 || d&descTable == 0 {
			return 0
		}
		table = d & descOA
	}
	return binary.LittleEndian.Uint64(mem.Bytes(table+(va>>12&0x1FF)*8, 8))
}

// descPerm says what EL0 may do with a page by its descriptor (ok false:
// nothing).
func descPerm(d uint64) (a64.Perm, bool) {
	if d&descValid == 0 || d&descTable == 0 || d&descAF == 0 || d&descAPEL0 == 0 {
		return 0, false
	}
	perm := a64.PermRead
	if d&descAPRO == 0 {
		perm |= a64.PermWrite
	}
	if d&descUXN == 0 {
		perm |= a64.PermExec
	}
	return perm, true
}

// walkPA translates va with the guest's tables: the physical address and
// what EL0 may do.
func walkPA(mem *PhysMem, root, va uint64) (uint64, a64.Perm, bool) {
	d := walkDesc(mem, root, va)
	perm, ok := descPerm(d)
	if !ok {
		return 0, 0, false
	}
	return d & descOA, perm, true
}

// covered is implemented by the address space (mm.AddressSpace.Covered).
type covered interface {
	Covered(va uint64) (covered, accessible bool)
}

// mapBlock maps the block holding va into the stub if its pages allow it,
// and reports whether it did. The pages must be mapped alike, at their
// places in one block of RAM; pages that the guest does not map at all may
// be the unused ones of the block (PhysMem.Reserved), which are then
// mapped with the others. A page that a mapping covers but that is not
// there yet must be faulted in first (fault > 0: its address).
//
// exec says that the guest runs code there. Until it does, an executable
// block with words that would be rewritten is mapped as it is, without
// execute: linkers put read-only data (tables, hashes) into executable
// segments, some of it looks like an svc, and the guest must read it as it
// is. Once code has run in a block, reads see the rewritten words.
func (s *stubMaps) mapBlock(v *VCPU, p *ipVP, va uint64, exec bool) (ok bool, fault uint64) {
	blk := va &^ blockMask
	if prot, ok := s.mapped[blk]; ok && exec && prot&(protExec|protWrite) == 0 {
		delete(s.mapped, blk)
		delete(s.ramOf, blk)
		s.os.unmapRange(blk, blk+blockSize)
	}
	ok = s.mapBlockCovered(v, p, va, exec, &fault)
	return ok, fault
}

func (s *stubMaps) mapBlockCovered(v *VCPU, p *ipVP, va uint64, exec bool, fault *uint64) bool {
	blk := va &^ blockMask
	if !s.os.mappable(blk) {
		return false
	}
	mem := p.bus.mem
	const n = blockSize / a64.PageSize
	var d [n]uint64
	var pms [n]a64.Perm
	pa0 := ^uint64(0)
	var perm a64.Perm
	mixed := ""
	for i := range d {
		d[i] = walkDesc(mem, p.bus.root, blk+uint64(i)*a64.PageSize)
		if d[i] == 0 {
			continue
		}
		pm, ok := descPerm(d[i])
		pa := d[i] & descOA
		pms[i] = pm
		switch {
		case !ok: // PROT_NONE and the like must fault
			return s.refuse(blk, "page %d not accessible", i)
		case pa0 == ^uint64(0):
			pa0, perm = pa-uint64(i)*a64.PageSize, pm
		case mixed != "":
		case pm != perm || pa != pa0+uint64(i)*a64.PageSize:
			if stubTrace {
				var pas [n]uint64
				var refs [n]uint32
				for k := range pas {
					dk := walkDesc(mem, p.bus.root, blk+uint64(k)*a64.PageSize)
					pas[k] = dk & descOA
					if dk != 0 {
						refs[k] = mem.RefCount(pas[k])
					}
				}
				mixed = fmt.Sprintf("page %d at %#x with %d, not %#x with %d: pages %#x refs %v", i, pa, pm, pa0+uint64(i)*a64.PageSize, perm, pas, refs)
			} else {
				mixed = "pages of different RAM or permissions"
			}
		}
	}
	if mixed != "" {
		return s.mapMixed(v, p, blk, &d, &pms, mixed, exec, fault)
	}
	if pa0 == ^uint64(0) || pa0&blockMask != 0 {
		return s.refuse(blk, "RAM at %#x", pa0)
	}
	base, end, ok := s.os.regionOf(mem, pa0)
	if !ok || pa0+blockSize > end {
		return s.refuse(blk, "RAM at %#x", pa0)
	}
	cov, _ := v.TLB.(covered)
	for i := range d {
		if d[i] != 0 {
			continue
		}
		q := blk + uint64(i)*a64.PageSize
		if cov == nil {
			return s.refuse(blk, "page %d not mapped (no way to tell why)", i)
		}
		// A page that may not be accessed (memory reserved for later, a
		// guard page) is as one that nothing covers: the block is mapped
		// with an unused page there, so that the others can be used
		// natively. Touching it does not fault, though it should.
		if c, a := cov.Covered(q); c && a {
			*fault = q
			return s.refuse(blk, "page %d not faulted in yet", i)
		}
		if !mem.Reserved(pa0+uint64(i)*a64.PageSize) && (perm&a64.PermWrite != 0 || !mem.FileBlock(pa0)) &&
			!mem.ReserveFree(pa0+uint64(i)*a64.PageSize) {
			if stubTrace {
				var refs [n]uint32
				for k := range refs {
					refs[k] = mem.RefCount(pa0 + uint64(k)*a64.PageSize)
				}
				return s.refuse(blk, "page %d not mapped, and its RAM in use (pa0 %#x perm %d refs %v descs %#x)", i, pa0, perm, refs, d)
			}
			return s.refuse(blk, "page %d not mapped, and its RAM in use", i)
		}
	}
	if perm&a64.PermExec != 0 && perm&a64.PermWrite == 0 && stubNoExec || perm&a64.PermExec == 0 && stubNoData {
		return false
	}
	var prot int32 = protRead
	if s.shadow == nil {
		// The guest's code as it is (Linux), writable or not.
		if perm&a64.PermExec != 0 {
			prot |= protExec
		}
		if perm&a64.PermWrite != 0 {
			prot |= protWrite
		}
	} else if perm&a64.PermWrite != 0 {
		prot |= protWrite
	} else if perm&a64.PermExec != 0 {
		// Executable and not writable: the rewritten copy.
		if !exec && rewritten(mem.Bytes(pa0, blockSize)) {
			if err := s.os.mapRAM(blk, blk+blockSize, pa0, protRead); err != nil {
				return false
			}
			s.mapped[blk] = protRead
			delete(s.ramOf, blk)
			return true
		}
		off, ok := s.shadow.get(mem, pa0, s.os.sites(blk))
		if !ok {
			return false
		}
		if err := s.os.mapShadow(blk, off, protRead|protExec); err != nil {
			return false
		}
		s.mapped[blk] = protRead | protExec
		s.copyAt[blk] = off
		delete(s.ramOf, blk)
		return true
	}
	// Elsewhere, writable and executable blocks are mapped without
	// execute: their code is interpreted (a JIT's, which changes).
	whole := perm&a64.PermExec == 0 || s.shadow == nil
	for _, di := range d {
		whole = whole && di != 0
	}
	// What a host window maps may be another's once its addresses are used
	// again, so ramOf does not have it (see remains).
	window := mem.window(pa0) != nil
	run := uint64(stubRun)
	if window {
		run = windowRun
	}
	lo, hi := blk, blk+blockSize
	if whole {
		// The blocks around it that are just as whole, with the same
		// protection, in the RAM that follows, at once: one mapping
		// costs as much as many.
		for lo > blk-run*blockSize && s.sameRun(p, lo-blockSize, pa0-(blk-lo)-blockSize, base, end, perm) {
			lo -= blockSize
		}
		for hi < blk+(run+1)*blockSize && s.sameRun(p, hi, pa0+(hi-blk), base, end, perm) {
			hi += blockSize
		}
	}
	if err := s.os.mapRAM(lo, hi, pa0-(blk-lo), prot); err != nil {
		return false
	}
	for b := lo; b < hi; b += blockSize {
		s.mapped[b] = prot
		if whole && !window {
			s.ramOf[b] = pa0 - blk + b // see flushRanges
		} else {
			delete(s.ramOf, b)
		}
	}
	return true
}

// stubRun is how many blocks on each side mapBlock maps with the one it
// must.
const stubRun = 15

// windowRun is stubRun for host windows (GPU memory): mapping one takes the
// stub some more system calls, and programs use most of it.
const windowRun = 512

// sameRun reports whether block b, not mapped yet, has its four pages at
// pa on, within [base, end), all with perm, so that it can be mapped with its neighbor.
func (s *stubMaps) sameRun(p *ipVP, b, pa, base, end uint64, perm a64.Perm) bool {
	mem := p.bus.mem
	if !s.os.mappable(b) || pa < base || pa+blockSize > end {
		return false
	}
	if _, ok := s.mapped[b]; ok {
		return false
	}
	for i := uint64(0); i < blockSize/a64.PageSize; i++ {
		d := walkDesc(mem, p.bus.root, b+i*a64.PageSize)
		pm, ok := descPerm(d)
		if !ok || pm != perm || d&descOA != pa+i*a64.PageSize {
			return false
		}
	}
	return true
}

// mapMixed maps a block whose pages are not one block of RAM with one
// permission, which the stub cannot map as it is. If none of them is
// writable and some are code (the end of .text and the start of .rodata
// or RELRO), it maps a copy: the code rewritten, the rest as it is, all
// readable and executable. Writable pages must be the guest's own, so
// such a block is refused (and its accesses interpreted), as is one with
// MAP_SHARED pages. Read-only pages of different blocks of RAM are copied
// alike, without execute. A store faults, and once the kernel has made
// the page writable (a copy on write), the block is unmapped.
func (s *stubMaps) mapMixed(v *VCPU, p *ipVP, blk uint64, d *[blockSize / a64.PageSize]uint64, pms *[blockSize / a64.PageSize]a64.Perm, why string, exec bool, fault *uint64) bool {
	var pas [blockSize / a64.PageSize]uint64
	var code uint8
	if s.mapPrivate(p, blk, d, pms) {
		return true
	}
	for i, di := range d {
		if di == 0 {
			cov, _ := v.TLB.(covered)
			if cov == nil {
				return s.refuse(blk, "%s; page %d not mapped", why, i)
			}
			if c, a := cov.Covered(blk + uint64(i)*a64.PageSize); c && a {
				*fault = blk + uint64(i)*a64.PageSize
				return s.refuse(blk, "%s; page %d not faulted in yet", why, i)
			}
			continue // nothing there: zeros
		}
		if pms[i]&a64.PermWrite != 0 || di&arm64.SwShared != 0 {
			// The guest's own, or another process's to change: a copy
			// would not see the stores.
			return s.refuse(blk, "%s", why)
		}
		if pms[i]&a64.PermExec != 0 {
			code |= 1 << i
		}
		pas[i] = di & descOA
	}
	if !exec {
		for i, pa := range pas {
			if code&(1<<i) != 0 && rewritten(p.bus.mem.Bytes(pa, a64.PageSize)) {
				code = 0 // see mapBlock
				break
			}
		}
	}
	if code != 0 && stubNoExec || code == 0 && stubNoData {
		return s.refuse(blk, "%s", why)
	}
	off, ok := s.shadow.getMixed(p.bus.mem, pas, code, s.os.sites(blk))
	if !ok {
		return false
	}
	prot := int32(protRead)
	if code != 0 {
		prot |= protExec
	}
	if err := s.os.mapShadow(blk, off, prot); err != nil {
		return false
	}
	s.mapped[blk] = prot
	s.copyAt[blk] = off
	delete(s.ramOf, blk)
	return true
}

// mapPrivate maps a block of RAM whose pages differ only in permission,
// some writable, as readable and writable: code there is interpreted.
// The others must be the process's alone (one reference, not MAP_SHARED),
// as a store to them does not fault.
func (s *stubMaps) mapPrivate(p *ipVP, blk uint64, d *[blockSize / a64.PageSize]uint64, pms *[blockSize / a64.PageSize]a64.Perm) bool {
	mem := p.bus.mem
	pa0, write := ^uint64(0), false
	for i, di := range d {
		if di == 0 || di&arm64.SwShared != 0 {
			return false
		}
		pa := di & descOA
		if i == 0 {
			pa0 = pa
		} else if pa != pa0+uint64(i)*a64.PageSize {
			return false
		}
		if pms[i]&a64.PermWrite != 0 {
			write = true
		} else if mem.RefCount(pa) != 1 {
			return false
		}
	}
	if !write || pa0&blockMask != 0 || pa0 < mem.Base || pa0+blockSize > mem.Base+mem.Size || stubNoData {
		return false
	}
	if err := s.os.mapRAM(blk, blk+blockSize, pa0, protRead|protWrite); err != nil {
		return false
	}
	s.mapped[blk] = protRead | protWrite
	delete(s.ramOf, blk)
	return true
}

func (s *stubMaps) refuse(blk uint64, format string, args ...any) bool {
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub: block %#x: "+format+"\n", append([]any{blk}, args...)...)
	}
	return false
}

// Diagnosis: interpret instead of mapping code (BACON_STUB_NOEXEC) or data
// (BACON_STUB_NODATA).
var (
	stubNoExec = os.Getenv("BACON_STUB_NOEXEC") != ""
	stubNoData = os.Getenv("BACON_STUB_NODATA") != ""
)

// stubTrace logs the exceptions of the stubs (BACON_STUB_TRACE=1).
var stubTrace = os.Getenv("BACON_STUB_TRACE") != ""

// emulate interprets the instruction at PC that the stub could not
// execute. After a fetch fault (exec), it goes on interpreting until the
// code reaches a block that can be mapped, so that code which cannot be
// (outside stubSpan, say) does not fault at every block.
func (s *stubMaps) emulate(v *VCPU, p *ipVP, exec bool) (*a64.Exception, error) {
	c := &p.cpu
	p.syncX()
	p.syncV()
	p.vDirty = true
	if x := c.Step(); x != nil || !exec {
		return x, nil
	}
	// Code that can never be mapped: at the interpreter's full speed
	// until it jumps to code that perhaps can.
	if x := s.os.runUnmappable(c); x != nil && x.Kind != a64.ExcReached {
		return x, nil
	}
	blk := c.PC &^ blockMask
	for n := 1; ; n++ {
		if b := c.PC &^ blockMask; b != blk {
			blk = b
			if x := s.os.runUnmappable(c); x != nil {
				if x.Kind != a64.ExcReached {
					return x, nil
				}
				blk = c.PC &^ blockMask
			}
			// Mapped without execute (writable code, or code with data):
			// still interpreted.
			if prot, ok := s.mapped[blk]; ok && prot&(protExec|protWrite) != 0 {
				if prot&protExec != 0 {
					return nil, nil
				}
			} else if ok, fault := s.mapBlock(v, p, c.PC, true); fault != 0 || ok && s.mapped[blk]&protExec != 0 {
				return nil, nil // mapped, or the next fault fills it in
			}
		}
		if n%1024 == 0 && c.TakeCancel() {
			return &a64.Exception{Kind: a64.ExcCanceled}, nil
		}
		if x := c.Step(); x != nil {
			return x, nil
		}
	}
}

// guestInsn reads the guest's instruction at va (not the rewritten copy).
func guestInsn(p *ipVP, va uint64) (uint32, bool) {
	pa, perm, ok := walkPA(p.bus.mem, p.bus.root, va)
	if !ok || perm&a64.PermExec == 0 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(p.bus.mem.Bytes(pa|va&(a64.PageSize-1), 4)), true
}

// shadowCache keeps the rewritten copies of executable blocks, by the
// physical address of the block, checked against the block's contents.
type shadowCache struct {
	mu    sync.Mutex
	entry sharedMem
	mem   []byte
	next  uint64
	gen   atomic.Uint64
	slots map[shadowKey]shadowSlot
	seed  maphash.Seed
}

// shadowKey is where the pages of a copy are, and which of them are code
// (a bit each): one block of RAM all code, for most.
type shadowKey struct {
	pas    [blockSize / a64.PageSize]uint64
	code   uint8
	fast   bool  // svc branch to slots (fastWin) ...
	thunks bool  // ... indirect branches to thunks (fastSites.thunks) ...
	rel    int64 // ... from a window this far below the block
}

type shadowSlot struct {
	off  uint64
	hash uint64
}

func (sc *shadowCache) init() error {
	e, b, err := newSharedMem(shadowSize)
	if err != nil {
		return err
	}
	sc.entry, sc.mem, sc.slots, sc.seed = e, b, map[shadowKey]shadowSlot{}, maphash.MakeSeed()
	return nil
}

func (sc *shadowCache) close() {
	if sc.mem != nil {
		freeSharedMem(sc.entry, sc.mem)
	}
}

// generation changes when slots are reused: stubs must drop their mappings.
func (sc *shadowCache) generation() uint64 { return sc.gen.Load() }

// get returns the offset of the rewritten copy of the block at pa.
func (sc *shadowCache) get(mem *PhysMem, pa uint64, fs *fastSites) (uint64, bool) {
	var k shadowKey
	for i := range k.pas {
		k.pas[i] = pa + uint64(i)*a64.PageSize
	}
	k.code = 1<<len(k.pas) - 1
	return sc.lookup(mem, k, fs)
}

// getMixed returns the offset of a copy of the pages at pas (0: zeros),
// those in code rewritten.
func (sc *shadowCache) getMixed(mem *PhysMem, pas [blockSize / a64.PageSize]uint64, code uint8, fs *fastSites) (uint64, bool) {
	return sc.lookup(mem, shadowKey{pas: pas, code: code}, fs)
}

func (sc *shadowCache) lookup(mem *PhysMem, k shadowKey, fs *fastSites) (uint64, bool) {
	var h maphash.Hash
	h.SetSeed(sc.seed)
	svc := false
	for i, pa := range k.pas {
		if pa != 0 {
			b := mem.Bytes(pa, a64.PageSize)
			h.Write(b)
			if k.code&(1<<i) != 0 && !svc {
				svc = hasSVC(b)
			}
		}
	}
	if fs != nil && (svc || fs.thunks) {
		if w, ok := window(fs.wins, fs.va); ok {
			k.fast, k.thunks, k.rel = svc, fs.thunks, int64(fs.va-w)
		}
	}
	sum := h.Sum64()
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sl, ok := sc.slots[k]; ok && sl.hash == sum {
		return sl.off, true
	}
	if sc.next+blockSize > shadowSize {
		// Full: start over. Stubs notice the new generation and remap.
		clear(sc.slots)
		sc.next = 0
		sc.gen.Add(1)
	}
	off := sc.next
	sc.next += blockSize
	for i, pa := range k.pas {
		dst := sc.mem[off+uint64(i)*a64.PageSize : off+uint64(i+1)*a64.PageSize]
		if pa == 0 {
			clear(dst)
			continue
		}
		copy(dst, mem.Bytes(pa, a64.PageSize))
		if k.code&(1<<i) != 0 {
			var svc func(o int) (uint32, bool)
			var branch func(o int, w uint32) (uint32, bool)
			base := k.rel + int64(i)*a64.PageSize
			if k.fast {
				svc = func(o int) (uint32, bool) {
					site := base + int64(o)
					slot, ok := fs.fw.slot(site)
					return arm64.B(int32(slot - site)), ok
				}
			}
			if k.thunks {
				branch = func(o int, w uint32) (uint32, bool) {
					to, call, ok := thunkFor(w)
					if !ok {
						return 0, false
					}
					if call {
						return 0x94000000 | uint32((to-(base+int64(o)))>>2)&0x03FFFFFF, true // bl
					}
					return arm64.B(int32(to - (base + int64(o)))), true
				}
			}
			rewriteCode(dst, svc, branch)
		}
	}
	sc.slots[k] = shadowSlot{off, sum}
	return off, true
}

// isSVC reports whether w is an svc. Linux takes any svc #imm for a system
// call; the host takes some for its own (svc #0x80 on macOS, svc #n on
// Windows), which the guest must never make: every svc is rewritten.
func isSVC(w uint32) bool { return w&0xFFE0001F == 0xD4000001 }

func hasSVC(b []byte) bool {
	for i := 0; i+4 <= len(b); i += 4 {
		if isSVC(binary.LittleEndian.Uint32(b[i:])) {
			return true
		}
	}
	return false
}

// isTPIDR reports whether w is msr tpidr_el0, xN or mrs xN, tpidr_el0 (which
// only macOS needs rewritten).
func isTPIDR(w uint32) bool { return w&^(1<<21|31) == 0xD51BD040 }

// rewritten reports whether b has words that rewriteCode changes.
func rewritten(b []byte) bool {
	for i := 0; i+4 <= len(b); i += 4 {
		if w := binary.LittleEndian.Uint32(b[i:]); isSVC(w) || isTPIDR(w) {
			return true
		}
	}
	return false
}

// What stopped a stub's thread, for handleExc.
type excKind int

const (
	excTrap    excKind = iota // a breakpoint the stub put there (or the guest's)
	excFault                  // a memory access that faulted, at addr
	excIllegal                // an instruction the host does not let the stub run
)

// access is the kind of a faulting access, if the host says.
type access int

const (
	accUnknown access = iota
	accRead
	accWrite
	accExec
)

type stubExc struct {
	kind excKind
	addr uint64
	acc  access
}

// handleExc deals with an exception of the thread, whose state is in p: it
// returns what to report, or nil to go on.
func (s *stubMaps) handleExc(v *VCPU, p *ipVP, e stubExc) (*a64.Exception, error) {
	c := &p.cpu
	switch e.kind {
	case excTrap:
		orig, ok := s.os.insnAt(p, c.PC)
		if !ok {
			return nil, fmt.Errorf("vm: stub stopped at %#x, which is not mapped", c.PC)
		}
		switch {
		case isSVC(orig):
			return &a64.Exception{Kind: a64.ExcSVC}, nil
		case orig&^31 == 0xD51BD040: // msr tpidr_el0, xN
			if rt := orig & 31; rt == 31 {
				c.TPIDR = 0
			} else {
				c.TPIDR = c.X[rt]
			}
			c.PC += 4
			return nil, nil
		case orig&0xFFE0001F == 0xD4200000: // the guest's own brk
			return &a64.Exception{Kind: a64.ExcBRK, Imm: uint16(orig >> 5)}, nil
		}
		return s.emulate(v, p, false) // a stale copy: interpret
	case excFault:
		// Without the kind of access, it is told from what is mapped, as
		// the ptrace backend does: a fault at the PC is a fetch; a fault in
		// a block mapped without write is a write; else a read, and if it
		// was a write, it faults again once the block is mapped.
		// Pointers may carry a tag in their top byte, which the MMU ignores
		// (TBI): the guest's tables and the stub's blocks are without it.
		addr := e.addr
		if addr&(1<<55) == 0 {
			addr &^= 0xff << 56
		}
		exec, write := e.acc == accExec, e.acc == accWrite
		if e.acc == accUnknown {
			exec = addr == c.PC
			if prot, ok := s.mapped[addr&^blockMask]; ok && !exec && prot&protWrite == 0 {
				write = true
			}
		}
		need := a64.PermRead
		switch {
		case exec:
			need = a64.PermExec
		case write:
			need = a64.PermWrite
		}
		if _, perm, ok := walkPA(p.bus.mem, p.bus.root, addr); !ok || perm&need != need {
			// The guest's own fault: for mm.
			if exec {
				return &a64.Exception{Kind: a64.ExcInstAbort, Addr: addr, FSC: a64.FSCTranslation}, nil
			}
			fsc := uint32(a64.FSCTranslation)
			if ok {
				fsc = a64.FSCPermission
			}
			return &a64.Exception{Kind: a64.ExcDataAbort, Addr: addr, Write: write, FSC: fsc}, nil
		}
		if addr != e.addr {
			// A tagged access to a block that is mapped already: the host
			// does not ignore tags (Windows). The interpreter does.
			want := int32(protRead)
			switch need {
			case a64.PermWrite:
				want = protWrite
			case a64.PermExec:
				want = protExec
			}
			if prot, ok := s.mapped[addr&^blockMask]; ok && prot&want == want {
				return s.emulate(v, p, exec)
			}
		}
		ok, fault := s.mapBlock(v, p, addr, exec)
		if fault != 0 {
			// Have mm fill in the block first; then it can be mapped.
			return &a64.Exception{Kind: a64.ExcDataAbort, Addr: fault, FSC: a64.FSCTranslation}, nil
		}
		if ok {
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: mapped %#x as %d\n", s.pid, addr&^blockMask, s.mapped[addr&^blockMask])
			}
			if exec && s.mapped[addr&^blockMask]&protExec == 0 {
				return s.emulate(v, p, true) // code in a block mapped as data
			}
			return nil, nil
		}
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: emulate at %#x (block of %#x)\n", s.pid, c.PC, addr)
		}
		return s.emulate(v, p, exec)
	}
	return s.emulate(v, p, false)
}
