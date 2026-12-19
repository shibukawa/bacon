package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mach"
	"github.com/shibukawa/bacon/internal/xlate"
)

// The stub backend runs guest code natively in processes of their own
// (tools/darwin/bacon-stub.c), without Hypervisor.framework; see
// docs/macos-without-hvf.md. It is the interpreter backend
// (interp_arm64.go) with a native engine: registers live in the
// interpreter's CPU, and run hands them to a thread of the stub instead
// of interpreting.
//
// Guest RAM is a Mach memory entry, mapped into bacon and, as the guest's
// page tables say, into the stub: a 16 KB block (the Mac's page) at a time,
// when its four 4 KB pages are mapped alike to a 16 KB block of RAM.
// Executable blocks are mapped from a copy whose svc and TPIDR_EL0
// accesses are rewritten (shadowCache). An access that the stub cannot
// make (a block of mixed pages, an address outside stubLow..stubHigh, an
// instruction that macOS does not allow) is made by interpreting that one
// instruction.

const (
	stubLow   = 0x70_0000_0000   // below: the stub's own memory and macOS's (on macOS 27, a reservation from 64 to 448 GB that cannot be mapped over)
	stubHigh  = 0x7F00_0000_0000 // from here: the stub's trampoline
	stubTramp = stubHigh
	blockSize = 16384
	blockMask = blockSize - 1

	stubCancelID = 0xCA9 // our message to a stub's exception port
	brkTLSDone   = 0x2FF // the trampoline's breakpoint
	brkRewritten = 0xB5C // what svc and MSR TPIDR_EL0 became
)

// stubLayout keeps address spaces where the stub can map them.
var stubLayout = [3]uint64{0x2AAA_AAAA_0000, 0x7EFF_F000_0000, 0x7EFF_FFFF_0000}

// interpLayout, for BACON_INTERP_BLOCKS (a diagnosis), makes the
// interpreter's memory as the stub backend lays it out.
func interpLayout(mem *PhysMem) {
	if os.Getenv("BACON_INTERP_BLOCKS") != "" {
		mem.blocks = true
		mem.initBlocks()
		l := stubLayout
		mem.layout = &l
	}
}

// UseStub reports whether BACON_BACKEND asks for the stub backend.
func UseStub() bool { return os.Getenv("BACON_BACKEND") == "stub" }

// stubPath finds the stub: BACON_STUB, or bacon-stub next to bacon.
func stubPath() (string, error) {
	if p := os.Getenv("BACON_STUB"); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("vm: no stub process (bacon-stub next to bacon, or BACON_STUB)")
}

// The processes that bacon starts run links to it elsewhere (procname.Exe),
// without the stub next to them: they find it in BACON_STUB, which bacon
// sets when the stub is next to it.
func init() {
	if os.Getenv("BACON_STUB") != "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	// Through the link in /usr/local/bin, say, to where bacon is.
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if p := filepath.Join(filepath.Dir(exe), "bacon-stub"); fileExists(p) {
		os.Setenv("BACON_STUB", p)
	}
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// stubMachine is the stub backend's part of a Machine.
type stubMachine struct {
	path   string
	ram    mach.Port // memory entry of guest RAM
	tramp  mach.Port // memory entry of the trampoline page
	shadow shadowCache
	fast   fastWin // system calls without exceptions (stub_fast_darwin_arm64.go)

	mu       sync.Mutex
	procs    []*stubProc             // by VP index
	xlates   map[[32]byte]*stubXlate // by the program's code (stub_xlate_darwin_arm64.go)
	xlateDir string                  // and on disk
}

// stubRAM backs guest RAM with the memory entry (PhysMem.ram).
type stubRAM struct{ entry mach.Port }

func (r stubRAM) commit(addr unsafe.Pointer, off, size uint64) error {
	_, err := mach.Map(mach.TaskSelf(), uint64(uintptr(addr)), size, mach.Fixed|mach.Overwrite, r.entry, off,
		mach.ProtRead|mach.ProtWrite, mach.ProtAll)
	return err
}

func (r stubRAM) decommit(addr unsafe.Pointer, off, size uint64) error {
	// The memory entry keeps the pages; the next commit must find zeros.
	clear(unsafe.Slice((*byte)(addr), size))
	return hostDecommit(addr, size)
}

func newStubMachine(cfg Config) (*Machine, error) {
	path, err := stubPath()
	if err != nil {
		return nil, err
	}
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	cfg.RAM = (cfg.RAM + blockMask) &^ blockMask
	ram, err := mach.NewMemoryEntry(cfg.RAM)
	if err != nil {
		return nil, err
	}
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		mach.Deallocate(ram)
		return nil, err
	}
	mem.ram = stubRAM{ram}
	mem.blocks = true
	mem.initBlocks()
	l := stubLayout
	mem.layout = &l
	mem.hintMin = stubLow
	sm := &stubMachine{path: path, ram: ram, procs: make([]*stubProc, cfg.VCPU), xlateDir: cfg.XlateCache}
	if err := sm.makeTramp(); err != nil {
		mem.Close()
		mach.Deallocate(ram)
		return nil, err
	}
	if err := sm.shadow.init(); err != nil {
		mem.Close()
		mach.Deallocate(ram)
		return nil, err
	}
	if !stubSlowCalls {
		if err := sm.fast.init(); err != nil {
			sm.shadow.close()
			mem.Close()
			mach.Deallocate(ram)
			return nil, err
		}
	}
	m := &Machine{Mem: mem}
	m.ip = &ipMachine{slots: make([]atomic.Pointer[ipVP], cfg.VCPU)}
	m.st = sm
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

// makeTramp writes the trampoline: it sets TPIDRRO_EL0, where the guest's
// TPIDR_EL0 lives, to x0 (the machine-dependent call that libSystem uses
// for its own thread pointer), then stops.
func (sm *stubMachine) makeTramp() error {
	e, err := mach.NewMemoryEntry(blockSize)
	if err != nil {
		return err
	}
	b, err := mach.MapLocal(e, 0, blockSize)
	if err != nil {
		mach.Deallocate(e)
		return err
	}
	le := binary.LittleEndian
	for i, w := range []uint32{
		0xD2B00010,                 // movz x16, #0x8000, lsl #16
		0xD2800043,                 // mov x3, #2
		0xD4001001,                 // svc #0x80
		0xD4200000 | brkTLSDone<<5, // brk #brkTLSDone
	} {
		le.PutUint32(b[4*i:], w)
	}
	mach.UnmapLocal(b)
	sm.tramp = e
	return nil
}

func (sm *stubMachine) close() {
	sm.mu.Lock()
	for i, p := range sm.procs {
		if p != nil {
			p.kill()
			sm.procs[i] = nil
		}
	}
	sm.mu.Unlock()
	sm.shadow.close()
	sm.fast.close()
	mach.Deallocate(sm.tramp)
	mach.Deallocate(sm.ram)
}

// proc returns the stub of VP index idx, started on first use.
func (sm *stubMachine) proc(idx uint32) (*stubProc, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if p := sm.procs[idx]; p != nil {
		return p, nil
	}
	p, err := sm.start(idx)
	if err != nil {
		return nil, err
	}
	sm.procs[idx] = p
	return p, nil
}

// stubProc is one stub process, with (once it ran) one thread.
type stubProc struct {
	sm     *stubMachine
	idx    uint32 // the VP index, and the thread's block in fastWin
	stub   *mach.Stub
	port   mach.Port // its exceptions, and our cancels
	thread mach.Port

	exc        mach.Exception
	inExc      bool // the thread waits for the reply to exc
	suspended  bool // the thread is suspended (after a cancel)
	running    atomic.Bool
	cancelSent atomic.Bool // a cancel message waits in the port

	mapped    map[uint64]int32  // block -> protection it is mapped with
	ramOf     map[uint64]uint64 // block -> its RAM, if mapped from it as it is
	owner     *ipVP             // the last to run; mappings belong to its address space
	root      uint64
	gen       uint64 // the owner's FlushGen the mappings are up to date with
	shadowGen uint64
	tls       uint64
	tlsSet    bool

	// The state of the last exception the thread was let go from, before
	// the reply replaced it: until the thread has run, its state still
	// reads as this one (see run's cancel).
	repliedTo mach.ThreadState
	replied   bool

	// System calls without exceptions (stub_fast_darwin_arm64.go).
	wins       [2]uint64 // the windows mapped
	winsMapped bool
	parked     *park // the thread waits in a system call

	retryMap uint64 // where the last fault for the kernel was

	// A program at low addresses (stub_xlate_darwin_arm64.go).
	xl       *stubXlate
	xlMapped bool
	npc      uint64 // the thread's PC as it stopped (translated)
}

func (sm *stubMachine) start(idx uint32) (*stubProc, error) {
	s, err := mach.StartStub(sm.path)
	if err != nil {
		return nil, fmt.Errorf("vm: start the stub: %w", err)
	}
	port, err := mach.NewReceivePort()
	if err != nil {
		s.Kill()
		return nil, err
	}
	p := &stubProc{sm: sm, idx: idx, stub: s, port: port, mapped: map[uint64]int32{}, ramOf: map[uint64]uint64{}}
	mask := uint32(mach.MaskBadAccess | mach.MaskBadInstruction | mach.MaskArithmetic | mach.MaskBreakpoint | mach.MaskSoftware)
	if err := mach.SetTaskExceptionPorts(s.Task, mask, port, mach.BehaviorStateIdentity|mach.CodesBit, mach.FlavorThread); err != nil {
		p.kill()
		return nil, err
	}
	if _, err := mach.Map(s.Task, stubTramp, blockSize, mach.Fixed|mach.Overwrite, sm.tramp, 0, mach.ProtRead|mach.ProtExec, mach.ProtRead|mach.ProtExec); err != nil {
		p.kill()
		return nil, err
	}
	if sm.fast.mem != nil && idx < fastMaxVP {
		// The doorbell: a message to our port, which the thread sends.
		if err := mach.InsertSendRight(s.Task, stubBell, port); err != nil {
			p.kill()
			return nil, err
		}
		b := sm.fast.block(idx)
		clear(b)
		le := binary.LittleEndian
		le.PutUint32(b[fbHdr:], 19)   // MACH_MSG_TYPE_COPY_SEND
		le.PutUint32(b[fbHdr+4:], 24) // size
		le.PutUint32(b[fbHdr+8:], stubBell)
		le.PutUint32(b[fbHdr+20:], doorbellID)
	}
	return p, nil
}

func (s *stubProc) kill() {
	s.stub.Kill()
	if s.thread != 0 {
		mach.Deallocate(s.thread)
	}
	mach.DestroyPort(s.port)
}

// cancel makes the thread leave guest code (see ipMachine's cancel).
func (s *stubProc) cancel() {
	// One cancel message at a time: the port takes few messages, and
	// those the kernel sends at every TLB shootdown would crowd out the
	// thread's ring (which is sent without waiting) and its exceptions.
	if s.running.Load() && s.cancelSent.CompareAndSwap(false, true) {
		if mach.SendEmpty(s.port, stubCancelID) != nil {
			s.cancelSent.Store(false)
		}
	}
}

// prepare brings the mappings up to date for p's address space.
func (s *stubProc) prepare(v *VCPU, p *ipVP) {
	if g := s.sm.shadow.generation(); s.owner != p || s.root != p.bus.root || s.shadowGen != g {
		s.unmapAll()
		s.owner, s.root, s.shadowGen = p, p.bus.root, g
	} else if p.needFlush {
		s.flushRanges(v, p)
	}
	p.needFlush = false
	s.gen = v.FlushGen
	s.mapWindows(v)
	s.mapXlate(v)
}

// unmapRange unmaps [lo, hi) but for the windows.
func (s *stubProc) unmapRange(lo, hi uint64) {
	for _, w := range s.wins {
		if s.winsMapped && w != 0 && w < hi && w+winSize > lo {
			if lo < w {
				s.unmapRange(lo, w)
			}
			if w+winSize < hi {
				s.unmapRange(w+winSize, hi)
			}
			return
		}
	}
	mach.Unmap(s.stub.Task, lo, hi-lo)
}

func (s *stubProc) unmapAll() {
	if len(s.mapped) == 0 {
		return
	}
	mach.Unmap(s.stub.Task, stubLow, stubHigh-stubLow)
	clear(s.mapped)
	clear(s.ramOf)
	s.winsMapped = false
	s.xlMapped = false // mapped again by prepare
}

// stubFlushRanges is how many changed ranges a flush removes one by one.
const stubFlushRanges = 16

func (s *stubProc) flushRanges(v *VCPU, p *ipVP) {
	if len(s.mapped) == 0 {
		return
	}
	var ranges [][2]uint64
	ok := v.TLB != nil && v.TLB.Invalidated(s.gen, func(start, end uint64) {
		ranges = append(ranges, [2]uint64{start, end})
	})
	if !ok || len(ranges) > stubFlushRanges {
		s.unmapAll()
		return
	}
	var blocks []uint64
	if s.xl != nil {
		// Memory below 4 GB is mapped at its alias.
		for _, r := range ranges {
			if r[0] < 1<<32 {
				ranges = append(ranges, [2]uint64{r[0] + xlate.AliasBase, min(r[1], 1<<32) + xlate.AliasBase})
			}
		}
	}
	for _, r := range ranges {
		lo, hi := r[0]&^blockMask, (r[1]+blockMask)&^blockMask
		lo, hi = max(lo, stubLow), min(hi, stubHigh)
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
	runs(unmap, func(lo, hi uint64) { s.unmapRange(lo, hi) })
	runs(protect, func(lo, hi uint64) {
		for lo < hi { // runs of one protection
			prot, end := s.mapped[lo], lo+blockSize
			for end < hi && s.mapped[end] == prot {
				end += blockSize
			}
			mach.Protect(s.stub.Task, lo, end-lo, prot)
			lo = end
		}
	})
}

// remains reports whether block b, mapped from RAM as it is, still has its
// four pages there with one protection, and which.
func (s *stubProc) remains(p *ipVP, b uint64) (int32, bool) {
	pa0, ok := s.ramOf[b]
	if !ok {
		return 0, false
	}
	g, alias := b, b >= xlate.AliasBase && b < aliasEnd
	if alias {
		g -= xlate.AliasBase
	}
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
		return mach.ProtRead | mach.ProtWrite, true
	}
	return mach.ProtRead, true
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
func (s *stubProc) mapBlock(v *VCPU, p *ipVP, va uint64) (ok bool, fault uint64) {
	ok = s.mapBlockCovered(v, p, va, &fault)
	return ok, fault
}

func (s *stubProc) mapBlockCovered(v *VCPU, p *ipVP, va uint64, fault *uint64) bool {
	blk := va &^ blockMask
	if blk < stubLow || blk+blockSize > stubHigh || inWindows(s.wins, blk) || s.xl != nil && inXlate(blk) {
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
		return s.mapMixed(v, p, blk, &d, &pms, mixed, fault)
	}
	if pa0 == ^uint64(0) || pa0&blockMask != 0 || pa0 < mem.Base || pa0+blockSize > mem.Base+mem.Size {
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
	var prot int32 = mach.ProtRead
	if perm&a64.PermWrite != 0 {
		prot |= mach.ProtWrite
	} else if perm&a64.PermExec != 0 {
		// Executable and not writable: the rewritten copy.
		off, ok := s.sm.shadow.get(mem, pa0, s.sites(blk))
		if !ok {
			return false
		}
		if _, err := mach.Map(s.stub.Task, blk, blockSize, mach.Fixed|mach.Overwrite, s.sm.shadow.entry, off,
			mach.ProtRead|mach.ProtExec, mach.ProtRead|mach.ProtExec); err != nil {
			return false
		}
		s.mapped[blk] = mach.ProtRead | mach.ProtExec
		delete(s.ramOf, blk)
		return true
	}
	// Writable and executable blocks are mapped without execute: their
	// code is interpreted (a JIT's, which changes).
	whole := d[0] != 0 && d[1] != 0 && d[2] != 0 && d[3] != 0 && perm&a64.PermExec == 0
	lo, hi := blk, blk+blockSize
	if whole {
		// The blocks around it that are just as whole, with the same
		// protection, in the RAM that follows, at once: one mapping
		// costs as much as many.
		for lo > blk-stubRun*blockSize && s.sameRun(p, lo-blockSize, pa0-(blk-lo)-blockSize, perm) {
			lo -= blockSize
		}
		for hi < blk+(stubRun+1)*blockSize && s.sameRun(p, hi, pa0+(hi-blk), perm) {
			hi += blockSize
		}
	}
	if _, err := mach.Map(s.stub.Task, lo, hi-lo, mach.Fixed|mach.Overwrite, s.sm.ram, pa0-(blk-lo)-mem.Base,
		prot, mach.ProtRead|mach.ProtWrite); err != nil {
		return false
	}
	for b := lo; b < hi; b += blockSize {
		s.mapped[b] = prot
		if whole {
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

// sameRun reports whether block b, not mapped yet, has its four pages at
// pa on, all with perm, so that it can be mapped with its neighbor.
func (s *stubProc) sameRun(p *ipVP, b, pa uint64, perm a64.Perm) bool {
	mem := p.bus.mem
	if b < stubLow || b+blockSize > stubHigh || inWindows(s.wins, b) || pa < mem.Base || pa+blockSize > mem.Base+mem.Size {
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
func (s *stubProc) mapMixed(v *VCPU, p *ipVP, blk uint64, d *[blockSize / a64.PageSize]uint64, pms *[blockSize / a64.PageSize]a64.Perm, why string, fault *uint64) bool {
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
	if code != 0 && stubNoExec || code == 0 && stubNoData {
		return s.refuse(blk, "%s", why)
	}
	off, ok := s.sm.shadow.getMixed(p.bus.mem, pas, code, s.sites(blk))
	if !ok {
		return false
	}
	prot := int32(mach.ProtRead)
	if code != 0 {
		prot |= mach.ProtExec
	}
	if _, err := mach.Map(s.stub.Task, blk, blockSize, mach.Fixed|mach.Overwrite, s.sm.shadow.entry, off,
		prot, mach.ProtRead|mach.ProtExec); err != nil {
		return false
	}
	s.mapped[blk] = prot
	delete(s.ramOf, blk)
	return true
}

// mapPrivate maps a block of RAM whose pages differ only in permission,
// some writable, as readable and writable: code there is interpreted.
// The others must be the process's alone (one reference, not MAP_SHARED),
// as a store to them does not fault.
func (s *stubProc) mapPrivate(p *ipVP, blk uint64, d *[blockSize / a64.PageSize]uint64, pms *[blockSize / a64.PageSize]a64.Perm) bool {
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
	if _, err := mach.Map(s.stub.Task, blk, blockSize, mach.Fixed|mach.Overwrite, s.sm.ram, pa0-mem.Base,
		mach.ProtRead|mach.ProtWrite, mach.ProtRead|mach.ProtWrite); err != nil {
		return false
	}
	s.mapped[blk] = mach.ProtRead | mach.ProtWrite
	delete(s.ramOf, blk)
	return true
}

func (s *stubProc) refuse(blk uint64, format string, args ...any) bool {
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub: block %#x: "+format+"\n", append([]any{blk}, args...)...)
	}
	return false
}

// getV reads the vector registers, FPCR and FPSR of the stopped thread.
// It retries while the thread is still on its way to stopping.
func (s *stubProc) getV(c *a64.CPU) error {
	if s.thread == 0 {
		return nil
	}
	var n mach.NEONState
	var err error
	for try := 0; try < 1000; try++ {
		if err = mach.GetNEONState(s.thread, &n); err == nil {
			c.V, c.FPCR, c.FPSR = n.V, uint64(n.FPCR), uint64(n.FPSR)
			return nil
		}
		runtime.Gosched()
	}
	return fmt.Errorf("vm: stub vector registers: %w", err)
}

func (s *stubProc) setV(c *a64.CPU) error {
	n := mach.NEONState{V: c.V, FPCR: uint32(c.FPCR), FPSR: uint32(c.FPSR)}
	return mach.SetNEONState(s.thread, &n)
}

func toThreadState(c *a64.CPU, st *mach.ThreadState) {
	copy(st.X[:], c.X[:29])
	st.FP, st.LR, st.SP, st.PC = c.X[29], c.X[30], c.SP, c.PC
	st.CPSR, st.Pad = uint32(c.NZCV), 0
}

func fromThreadState(st *mach.ThreadState, c *a64.CPU) {
	copy(c.X[:29], st.X[:])
	c.X[29], c.X[30], c.SP, c.PC = st.FP, st.LR, st.SP, st.PC
	c.NZCV = uint64(st.CPSR) & 0xF000_0000
}

// resume lets the stopped thread continue with st (its state as edited).
func (s *stubProc) resume(st *mach.ThreadState) error {
	if s.inExc {
		s.replied, s.repliedTo = true, *s.exc.State
		*s.exc.State = *st
		s.inExc = false
		if err := s.exc.Reply(); err != nil {
			return err
		}
	} else if err := mach.SetThreadState(s.thread, st); err != nil {
		return err
	}
	if s.suspended {
		s.suspended = false
		return mach.ResumeThread(s.thread)
	}
	return nil
}

// receive receives the next message: an exception of the current thread
// (true), or a cancel (false, with id). Exceptions of threads that are gone
// (ended at a cancel) are dropped.
func (s *stubProc) receive(timeoutMS int) (exc bool, id int32, err error) {
	for {
		id, err := s.exc.Receive(s.port, timeoutMS)
		if err != nil {
			return false, 0, err
		}
		if !mach.IsException(id) {
			if id == stubCancelID {
				s.cancelSent.Store(false)
			}
			return false, id, nil
		}
		mine := s.exc.Thread == s.thread
		mach.Deallocate(s.exc.Thread)
		mach.Deallocate(s.exc.Task)
		if mine {
			return true, id, nil
		}
	}
}

// What the thread did, as wait tells.
const (
	evExc    = iota // raised an exception (s.exc)
	evCancel        // nothing: stopped for a cancel
	evCall          // rang for a system call (stub_fast_darwin_arm64.go)
)

// take takes what the thread rang for with message id.
func (s *stubProc) take(id int32, c *a64.CPU, p *ipVP) (int, bool) {
	// Whatever the message (a ring or a cancel): the thread's block says
	// whether it waits in a call.
	if s.takeCall(c, p) {
		return evCall, true
	}
	return 0, false
}

// wait waits for the thread's next exception or system call, or for a
// cancel.
func (s *stubProc) wait(c *a64.CPU, p *ipVP) (int, error) {
	for {
		exc, id, err := s.receive(-1)
		if err != nil {
			return 0, err
		}
		if exc {
			s.inExc = true
			return evExc, nil
		}
		// A call is in its block whether or not its ring came (one sent
		// to a full port is dropped).
		if ev, ok := s.take(id, c, p); ok {
			return ev, nil
		}
		if id == stubCancelID && c.TakeCancel() {
			// Stop the thread. If it raised an exception or rang just
			// then, that comes first.
			if err := mach.SuspendThread(s.thread); err != nil {
				return 0, fmt.Errorf("suspend: %w", err)
			}
			s.suspended = true
			if ev, ok := s.drain(c, p, 0); ok {
				return ev, nil
			}
			return evCancel, nil
		}
	}
}

// drain takes a message that came in time: an exception or a system call,
// to be dealt with before the cancel, which stays pending.
func (s *stubProc) drain(c *a64.CPU, p *ipVP, timeoutMS int) (int, bool) {
	for {
		exc, id, err := s.receive(timeoutMS)
		if err != nil {
			if s.takeCall(c, p) { // rang, but the ring was dropped
				c.Cancel()
				return evCall, true
			}
			return 0, false
		}
		if exc {
			s.inExc = true
			c.Cancel() // still leave once the exception is done
			return evExc, true
		}
		if ev, ok := s.take(id, c, p); ok {
			c.Cancel()
			return ev, true
		}
	}
}

// settle lets a thread that a cancel stopped in a window (on its way into
// or out of a system call) go on until it is out, or has rung.
func (s *stubProc) settle(c *a64.CPU, p *ipVP, st *mach.ThreadState) (int, error) {
	for inWindows(s.wins, st.PC) || s.midXlate(st.PC) {
		if err := mach.ResumeThread(s.thread); err != nil {
			return 0, err
		}
		s.suspended = false
		if ev, ok := s.drain(c, p, 1); ok {
			return ev, nil
		}
		if err := mach.SuspendThread(s.thread); err != nil {
			return 0, err
		}
		s.suspended = true
		if ev, ok := s.drain(c, p, 0); ok {
			return ev, nil
		}
		if err := mach.GetThreadState(s.thread, st); err != nil {
			return 0, err
		}
	}
	return evCancel, nil
}

// sameState compares thread states but for the bits of CPSR other than
// NZCV and the flags, which the kernel may change.
func sameState(a, b *mach.ThreadState) bool {
	x, y := *a, *b
	x.CPSR &= 0xF000_0000
	y.CPSR &= 0xF000_0000
	x.Pad, y.Pad = 0, 0
	return x == y
}

// retire ends the thread after a cancel read its state. Whether it had
// begun to raise an exception that has not come yet cannot be told; ended,
// it raises none, and the next run makes a new thread.
func (s *stubProc) retire() {
	mach.TerminateThread(s.thread)
	mach.Deallocate(s.thread)
	s.thread = 0
	s.inExc, s.suspended, s.tlsSet, s.replied = false, false, false, false
	s.parked = nil
	if s.sm.fast.mem != nil && s.idx < fastMaxVP {
		s.sm.fast.setThread(s.idx, 0)
		s.sm.fast.state(s.idx).Store(fastIdle)
	}
}

// restart makes a new thread for p, with all of its state.
func (s *stubProc) restart(p *ipVP) error {
	p.syncV()
	if err := s.startThread(p.cpu.TPIDR); err != nil {
		return err
	}
	p.vDirty = true // a new thread has none of them
	return nil
}

// startThread makes the stub's thread, at the trampoline, which sets its
// TLS register and stops.
func (s *stubProc) startThread(tls uint64) error {
	st := mach.ThreadState{PC: stubTramp}
	st.X[0] = tls
	t, err := mach.CreateThread(s.stub.Task, &st)
	if err != nil {
		return err
	}
	s.thread = t
	if s.sm.fast.mem != nil && s.idx < fastMaxVP {
		tid, err := mach.ThreadID(t)
		if err != nil {
			return err
		}
		s.sm.fast.setThread(s.idx, tid)
	}
	return s.waitTramp(tls)
}

// setTLS runs the trampoline on the stopped thread.
func (s *stubProc) setTLS(tls uint64) error {
	var st mach.ThreadState
	if s.inExc {
		st = *s.exc.State
	} else if err := mach.GetThreadState(s.thread, &st); err != nil {
		return err
	}
	st.PC, st.X[0] = stubTramp, tls
	if err := s.resume(&st); err != nil {
		return err
	}
	return s.waitTramp(tls)
}

func (s *stubProc) waitTramp(tls uint64) error {
	for {
		exc, _, err := s.receive(-1)
		if err != nil {
			return err
		}
		if !exc {
			continue // a cancel: the request stays in the CPU
		}
		s.inExc = true
		if s.exc.Type == mach.ExcBreakpoint && s.exc.State.PC == stubTramp+12 {
			s.tls, s.tlsSet = tls, true
			return nil
		}
		return fmt.Errorf("vm: stub trampoline: exception %d at %#x", s.exc.Type, s.exc.State.PC)
	}
}

var errStubBroken = errors.New("vm: the stub's thread stopped unexpectedly")

// run runs p's guest code natively until something for the kernel.
func (s *stubProc) run(v *VCPU, p *ipVP) (*a64.Exception, error) {
	c := &p.cpu
	canceled := &a64.Exception{Kind: a64.ExcCanceled}
	svc := &a64.Exception{Kind: a64.ExcSVC}
	s.running.Store(true)
	defer s.running.Store(false)
	s.prepare(v, p)
	if s.retryMap != 0 {
		// The kernel has dealt with the fault there (a page filled in, a
		// copy on write): map the block now rather than at the next fault.
		if s.xl != nil && s.retryMap < 1<<32 {
			s.mapAlias(v, p, s.retryMap+xlate.AliasBase)
		} else {
			s.mapBlock(v, p, s.retryMap)
		}
		s.retryMap = 0
	}
	waiting := false // the thread runs: wait for it
	if s.parked != nil {
		// The thread waits in the system call the kernel just did.
		switch {
		case c.TakeCancel():
			return canceled, nil
		case s.simpleReturn(p):
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: return %#x\n", s.stub.PID, c.X[0])
			}
			if err := s.finishCall(c.X[0]); err != nil {
				return nil, err
			}
			waiting = true
		default:
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: not simple: pc %#x (site %#x) same p %v\n", s.stub.PID, c.PC, s.parked.site, s.parked.p == p)
			}
			if s.parked.p == p {
				p.syncV()
			}
			s.retire()
		}
	}
	if s.thread == 0 {
		if err := s.restart(p); err != nil {
			return nil, err
		}
	}
	for {
		if !waiting {
			if c.TakeCancel() {
				return canceled, nil
			}
			if !s.tlsSet || s.tls != c.TPIDR {
				if err := s.setTLS(c.TPIDR); err != nil {
					return nil, fmt.Errorf("vm: stub TLS: %w", err)
				}
			}
			if p.vDirty {
				p.syncV()
				if err := s.setV(c); err != nil {
					return nil, fmt.Errorf("vm: stub vector registers: %w", err)
				}
				p.vDirty = false
			}
			var st mach.ThreadState
			toThreadState(c, &st)
			s.toNative(&st)
			if err := s.resume(&st); err != nil {
				return nil, fmt.Errorf("vm: resume the stub: %w", err)
			}
		}
		ev, ok := 0, false
		if waiting && watchFor > 0 {
			ev, ok = s.watch(c, p) // the next system call, soon?
		}
		if !ok {
			var err error
			if ev, err = s.wait(c, p); err != nil {
				return nil, fmt.Errorf("vm: wait for the stub: %w", err)
			}
		}
		waiting = false
		p.vStale = true
		if ev == evCancel {
			st := new(mach.ThreadState)
			if err := mach.GetThreadState(s.thread, st); err != nil {
				return nil, fmt.Errorf("vm: stub state after a cancel: %w", err)
			}
			var err error
			if ev, err = s.settle(c, p, st); err != nil {
				return nil, fmt.Errorf("vm: stub state after a cancel: %w", err)
			}
			if ev == evCancel {
				if s.replied && sameState(st, &s.repliedTo) {
					// The thread has not run since the reply: the state
					// is still the one in the CPU, which the reply carried.
					toThreadState(c, st)
				}
				fromThreadState(st, c)
				s.toGuest(c)
				if err := s.getV(c); err != nil {
					return nil, err
				}
				p.vStale = false
				s.retire()
				return canceled, nil
			}
		}
		if ev == evCall {
			return svc, nil
		}
		if ev == evExc {
			fromThreadState(s.exc.State, c)
			s.toGuest(c)
		}
		x, err := s.handle(v, p)
		if x != nil && (x.Kind == a64.ExcDataAbort || x.Kind == a64.ExcInstAbort) {
			s.retryMap = x.Addr
		}
		if err != nil || x != nil {
			return x, err
		}
	}
}

// Diagnosis: interpret instead of mapping code (BACON_STUB_NOEXEC) or data
// (BACON_STUB_NODATA).
var (
	stubNoExec = os.Getenv("BACON_STUB_NOEXEC") != ""
	stubNoData = os.Getenv("BACON_STUB_NODATA") != ""
)

// stubTrace logs the exceptions of the stubs (BACON_STUB_TRACE=1).
var stubTrace = os.Getenv("BACON_STUB_TRACE") != ""

// handle deals with the thread's exception: it returns what to report, or
// nil to go on.
func (s *stubProc) handle(v *VCPU, p *ipVP) (*a64.Exception, error) {
	c := &p.cpu
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub %d: exc %d pc %#x codes %#x %#x\n", s.stub.PID, s.exc.Type, c.PC, s.exc.Code[0], s.exc.Code[1])
	}
	if inWindows(s.wins, c.PC) {
		return s.handleInWindow(v, p)
	}
	if s.xl != nil {
		if x, done, err := s.handleXlate(v, p); done {
			return x, err
		}
	}
	switch s.exc.Type {
	case mach.ExcBreakpoint:
		orig, ok := s.insnAt(p, c.PC)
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
	case mach.ExcBadAccess:
		// The exception carries the address but not the kind of access
		// (thread_get_state of the exception state can fail while the
		// thread is being stopped), so it is told from what is mapped, as
		// the ptrace backend does: a fault at the PC is a fetch; a fault in
		// a block mapped without write is a write; else a read, and if it
		// was a write, it faults again once the block is mapped.
		addr := s.exc.Code[1]
		exec := addr == c.PC
		write := false
		if prot, ok := s.mapped[addr&^blockMask]; ok && !exec && prot&mach.ProtWrite == 0 {
			write = true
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
		ok, fault := s.mapBlock(v, p, addr)
		if fault != 0 {
			// Have mm fill in the block first; then it can be mapped.
			return &a64.Exception{Kind: a64.ExcDataAbort, Addr: fault, FSC: a64.FSCTranslation}, nil
		}
		if ok {
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: mapped %#x as %d\n", s.stub.PID, addr&^blockMask, s.mapped[addr&^blockMask])
			}
			if exec && s.mapped[addr&^blockMask]&mach.ProtExec == 0 {
				return s.emulate(v, p, true) // code in a block mapped as data
			}
			return nil, nil
		}
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: emulate at %#x (block of %#x)\n", s.stub.PID, c.PC, addr)
		}
		return s.emulate(v, p, exec)
	case mach.ExcBadInstruction, mach.ExcArithmetic:
		return s.emulate(v, p, false)
	}
	return nil, fmt.Errorf("%w: exception %d at %#x (codes %#x %#x)", errStubBroken, s.exc.Type, c.PC, s.exc.Code[0], s.exc.Code[1])
}

// emulate interprets the instruction at PC that the stub could not
// execute. After a fetch fault (exec), it goes on interpreting until the
// code reaches a block that can be mapped, so that code which cannot be
// (below stubLow, say) does not fault at every block.
func (s *stubProc) emulate(v *VCPU, p *ipVP, exec bool) (*a64.Exception, error) {
	c := &p.cpu
	p.syncV()
	p.vDirty = true
	if x := c.Step(); x != nil || !exec {
		return x, nil
	}
	if c.PC < stubLow || c.PC >= stubHigh {
		// Code that can never be mapped: at the interpreter's full speed
		// until it jumps to code that perhaps can.
		x := c.RunOutside(stubLow, stubHigh)
		if x.Kind != a64.ExcReached {
			return x, nil
		}
	}
	blk := c.PC &^ blockMask
	for n := 1; ; n++ {
		if b := c.PC &^ blockMask; b != blk {
			blk = b
			if c.PC < stubLow || c.PC >= stubHigh {
				if x := c.RunOutside(stubLow, stubHigh); x.Kind != a64.ExcReached {
					return x, nil
				}
				blk = c.PC &^ blockMask
			}
			// Mapped without execute (writable code, or code with data):
			// still interpreted.
			if prot, ok := s.mapped[blk]; ok {
				if prot&mach.ProtExec != 0 {
					return nil, nil
				}
			} else if ok, fault := s.mapBlock(v, p, c.PC); fault != 0 || ok && s.mapped[blk]&mach.ProtExec != 0 {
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
	entry mach.Port
	mem   []byte
	next  uint64
	gen   atomic.Uint64
	slots map[shadowKey]shadowSlot
	seed  maphash.Seed
}

// shadowKey is where the pages of a copy are, and which of them are code
// (a bit each): one block of RAM all code, for most.
type shadowKey struct {
	pas  [blockSize / a64.PageSize]uint64
	code uint8
	fast bool  // svc branch to slots (fastWin) ...
	rel  int64 // ... from a window this far below the block
}

type shadowSlot struct {
	off  uint64
	hash uint64
}

const shadowSize = 256 << 20

func (sc *shadowCache) init() error {
	e, err := mach.NewMemoryEntry(shadowSize)
	if err != nil {
		return err
	}
	b, err := mach.MapLocal(e, 0, shadowSize)
	if err != nil {
		mach.Deallocate(e)
		return err
	}
	sc.entry, sc.mem, sc.slots, sc.seed = e, b, map[shadowKey]shadowSlot{}, maphash.MakeSeed()
	return nil
}

func (sc *shadowCache) close() {
	if sc.mem != nil {
		mach.UnmapLocal(sc.mem)
		mach.Deallocate(sc.entry)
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
	if svc && fs != nil {
		if w, ok := window(fs.wins, fs.va); ok {
			k.fast, k.rel = true, int64(fs.va-w)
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
			if k.fast {
				base := k.rel + int64(i)*a64.PageSize
				svc = func(o int) (uint32, bool) {
					site := base + int64(o)
					slot, ok := fs.fw.slot(site)
					return arm64.B(int32(slot - site)), ok
				}
			}
			rewriteCode(dst, svc)
		}
	}
	sc.slots[k] = shadowSlot{off, sum}
	return off, true
}

func hasSVC(b []byte) bool {
	for i := 0; i+4 <= len(b); i += 4 {
		if isSVC(binary.LittleEndian.Uint32(b[i:])) {
			return true
		}
	}
	return false
}

// isSVC reports whether w is an svc. Linux takes any svc #imm for a system
// call; macOS takes svc #0x80 for one of its own, which the guest must
// never make: every svc is rewritten.
func isSVC(w uint32) bool { return w&0xFFE0001F == 0xD4000001 }

// rewriteCode turns svc and MSR TPIDR_EL0 into breakpoints, and MRS
// TPIDR_EL0 into MRS TPIDRRO_EL0 (where the stub keeps the guest's TLS).
// svc, if not nil, gives a branch to the svc's slot instead (fastWin).
func rewriteCode(b []byte, svc func(off int) (uint32, bool)) {
	le := binary.LittleEndian
	for i := 0; i+4 <= len(b); i += 4 {
		w := le.Uint32(b[i:])
		if isSVC(w) && svc != nil {
			if br, ok := svc(i); ok {
				le.PutUint32(b[i:], br)
				continue
			}
		}
		switch {
		case isSVC(w), w&^31 == 0xD51BD040:
			le.PutUint32(b[i:], 0xD4200000|brkRewritten<<5)
		case w&^31 == 0xD53BD040:
			le.PutUint32(b[i:], 0xD53BD060|w&31)
		}
	}
}
