package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/winstub"
)

// The stub backend on Windows: guest code runs natively in processes that
// bacon debugs, without the Windows Hypervisor Platform (see
// docs/windows-without-whp.md and stub_arm64.go). A stub is the bacon
// executable started suspended, with the guest's ranges of its address
// space reserved before Windows puts anything there, and stopped at the
// loader's breakpoint: its initial thread runs guest code, and the
// executable's own code never runs (winstub.StartStub).
//
// Guest RAM is a section for each chunk (commitChunk), mapped into bacon
// and, as the guest's page tables say, into the stub: views of 16 KB blocks
// (as on macOS: Windows could map 4 KB pages, but each view costs), or of
// runs of blocks, in placeholders. Executable pages are mapped from a
// copy whose svc are rewritten (shadowCache). Exceptions of the stub's
// thread come to its debug object; bacon reads and writes the thread's
// registers while it is stopped there.

const (
	blockSize = 16384 // as on macOS: fewer views to map, and runs of RAM that follows
	blockMask = blockSize - 1

	// What svc becomes where no slot is in reach: a brk that Windows
	// reports as an illegal instruction (only brk #0xF000 is a breakpoint).
	insnBrkRewritten = 0xD4200000 | 0xB5C<<5
	insnBrkF000      = 0xD43E0000

	shadowSize = 64 << 20 // committed: the paging file holds it all

	lowLo, lowHi = 0x10000, 0x7FFE0000 // below: nothing; above: KUSER_SHARED_DATA
	highLo       = 4 << 40             // below: the stub's stack, PEB, heaps
	engineLo     = 0x7EDF_FF00_0000    // from here: the backend's own pages
	highHi       = 0x7EE0_0000_0000    // above: Windows's images
	stubTramp    = engineLo            // the trampoline that sets TPIDR_EL0
	stubAttempts = 12                  // stubs to try when a range is taken
	ss           = 1 << 21             // PSTATE.SS: single step

	pageReadOnly = windows.PAGE_READONLY
	pageRW       = windows.PAGE_READWRITE
	pageRX       = windows.PAGE_EXECUTE_READ
	noAccess     = windows.PAGE_NOACCESS

	stubTrampCode = 0xD51BD040 // msr tpidr_el0, x0
)

// The ranges of a stub's address space reserved for the guest: low, where
// programs that are not PIE are, and high, for the rest and the backend.
var stubRanges = []winstub.Range{{Lo: lowLo, Hi: lowHi}, {Lo: highLo, Hi: highHi}}

// stubSpan bounds the ranges.
var stubSpan = [2]uint64{lowLo, engineLo}

// stubLayout keeps address spaces where the stub can map them: PIE base,
// mmap top, stack top.
var stubLayout = [3]uint64{0x2AAA_AAAA_0000, 0x7EDF_E000_0000, 0x7EDF_EFFF_0000}

// interpLayout lays the interpreter's memory out as usual.
func interpLayout(mem *PhysMem) {}

// UseStub reports whether BACON_BACKEND asks for the stub backend.
func UseStub() bool { return os.Getenv("BACON_BACKEND") == "stub" }

// sharedMem is memory that stubs map: a section.
type sharedMem = windows.Handle

// newSharedMem makes size bytes of memory to share with stubs, and maps it
// here.
func newSharedMem(size uint64) (sharedMem, []byte, error) {
	h, err := winstub.NewSection(size)
	if err != nil {
		return 0, nil, err
	}
	a, err := windows.MapViewOfFile(h, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, uintptr(size))
	if err != nil {
		windows.CloseHandle(h)
		return 0, nil, fmt.Errorf("MapViewOfFile(%d): %w", size, err)
	}
	return h, unsafe.Slice(*(**byte)(unsafe.Pointer(&a)), size), nil
}

func freeSharedMem(h sharedMem, b []byte) {
	windows.UnmapViewOfFile(uintptr(unsafe.Pointer(&b[0])))
	windows.CloseHandle(h)
}

// thunkFor: no thunks for indirect branches here (no translations).
func thunkFor(w uint32) (off int64, call, ok bool) { return 0, false, false }

func (s *stubProc) wantThunks() bool { return false }

// rewriteCode turns svc into a breakpoint, or, with svc, into a branch
// to its slot (fastWin), and MSR TPIDR_EL0 into a breakpoint: the thread
// keeps TPIDR_EL0 (but across NT system calls, which only the backend's
// own code makes), so MRS runs as it is, but bacon must know what is
// written (CONTEXT does not have it).
func rewriteCode(b []byte, svc func(off int) (uint32, bool), branch func(off int, w uint32) (uint32, bool)) {
	le := binary.LittleEndian
	for i := 0; i+4 <= len(b); i += 4 {
		switch w := le.Uint32(b[i:]); {
		case isSVC(w):
			if svc != nil {
				if br, ok := svc(i); ok {
					le.PutUint32(b[i:], br)
					continue
				}
			}
			le.PutUint32(b[i:], insnBrkRewritten)
		case w&^31 == 0xD51BD040: // msr tpidr_el0, xN
			le.PutUint32(b[i:], insnBrkRewritten)
		}
	}
}

// stubMachine is the stub backend's part of a Machine.
type stubMachine struct {
	mem      *PhysMem
	sections []atomic.Uintptr // by chunk: the section of guest RAM
	shadow   shadowCache
	fast     fastWin // system calls without debug events (stub_fast_windows_arm64.go)
	tramp    sharedMem
	trampMem []byte

	cache    windows.Handle // the section of the shared page cache, if attached
	cacheOff uint64         // of its data pages

	mu     sync.Mutex
	procs  []*stubSet // by VP index
	closed bool
	starts sync.WaitGroup // of the stubs that proc starts
}

// stubRAM backs guest RAM with a section for each chunk (PhysMem.ram).
type stubRAM struct{ sm *stubMachine }

func (r stubRAM) commit(addr unsafe.Pointer, off, size uint64) error {
	i := off / commitChunk
	if r.sm.sections[i].Load() != 0 {
		return nil // a decommit that failed left it there
	}
	h, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, uint32(size>>32), uint32(size), nil)
	if err != nil {
		return fmt.Errorf("CreateFileMapping(%d): %w", size, err)
	}
	if err := splitPlaceholder(uintptr(addr), uintptr(size)); err != nil {
		windows.CloseHandle(h)
		return err
	}
	if err := winstub.MapView(h, windows.CurrentProcess(), uint64(uintptr(addr)), size, 0, pageRW); err != nil {
		windows.CloseHandle(h)
		return err
	}
	r.sm.sections[i].Store(uintptr(h))
	return nil
}

func (r stubRAM) decommit(addr unsafe.Pointer, off, size uint64) error {
	if err := hostDecommit(addr, size); err != nil {
		return err
	}
	// Stubs may still map pages of it until they flush: the section lives
	// as long as they do.
	if h := r.sm.sections[off/commitChunk].Swap(0); h != 0 {
		windows.CloseHandle(windows.Handle(h))
	}
	return nil
}

// newStubMachine makes a machine whose guest code runs in stubs.
func newStubMachine(cfg Config) (*Machine, error) {
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	cfg.RAM = (cfg.RAM + commitChunk - 1) &^ (commitChunk - 1)
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		return nil, err
	}
	sm := &stubMachine{sections: make([]atomic.Uintptr, cfg.RAM/commitChunk), procs: make([]*stubSet, cfg.VCPU)}
	mem.ram = stubRAM{sm}
	l := stubLayout
	mem.layout = &l
	mem.hintMin = highLo
	mem.blocks = true
	mem.initBlocks()
	if c := cfg.Shared; c != nil {
		if h, off, ok := c.Section(); ok {
			mem.attachShared(c, 1<<40, func(uintptr, uint64, uint64, uint32) error { return nil })
			sm.cache, sm.cacheOff = h, off
		}
	}
	sm.mem = mem
	if err := sm.shadow.init(); err != nil {
		mem.Close()
		return nil, err
	}
	if sm.tramp, sm.trampMem, err = newSharedMem(blockSize); err != nil {
		sm.shadow.close()
		mem.Close()
		return nil, err
	}
	sm.initFast()
	if sm.fast.mem != nil {
		mem.windowAfter = lowWindow
	}
	binary.LittleEndian.PutUint32(sm.trampMem[0:], stubTrampCode)
	binary.LittleEndian.PutUint32(sm.trampMem[4:], insnBrkF000)
	m := &Machine{Mem: mem, tcr: arm64.TCR(arm64.IPSForBits(40))}
	m.ip = &ipMachine{slots: make([]atomic.Pointer[ipVP], cfg.VCPU)}
	m.st = sm
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

func (sm *stubMachine) close() {
	sm.mu.Lock()
	sm.closed = true
	sm.mu.Unlock()
	sm.starts.Wait()
	sm.mu.Lock()
	for i, ss := range sm.procs {
		if ss != nil {
			ss.kill()
			sm.procs[i] = nil
		}
	}
	sm.mu.Unlock()
	sm.shadow.close()
	sm.fast.close()
	if sm.trampMem != nil {
		freeSharedMem(sm.tramp, sm.trampMem)
	}
}

// closeRAM closes the sections of guest RAM, after PhysMem.Close.
func (sm *stubMachine) closeRAM() {
	for i := range sm.sections {
		if h := sm.sections[i].Swap(0); h != 0 {
			windows.CloseHandle(windows.Handle(h))
		}
	}
}

// proc returns the stubs of VP index idx, the first started on first use.
// Only the thread that has the VP calls it. The stubs of several VPs start at
// the same time: each takes some 10 ms, more on a busy machine, and all
// threads of a restored container need theirs at once.
func (sm *stubMachine) proc(idx uint32) (*stubSet, error) {
	sm.mu.Lock()
	ss := sm.procs[idx]
	if ss != nil || sm.closed {
		sm.mu.Unlock()
		if ss == nil {
			return nil, errors.New("vm: the machine is closed")
		}
		return ss, nil
	}
	sm.starts.Add(1)
	sm.mu.Unlock()
	defer sm.starts.Done()
	p, err := sm.start(idx)
	if err != nil {
		return nil, err
	}
	ss = &stubSet{sm: sm, idx: idx, procs: []*stubProc{p}, cur: p}
	sm.mu.Lock()
	sm.procs[idx] = ss
	sm.mu.Unlock()
	return ss, nil
}

// stubsPerVP is how many stubs a VP keeps, each with the mappings of an
// address space: a shell and the programs it starts take turns on a VP
// (fork, exec, wait), and a stub that changes address spaces loses all its
// mappings, its windows (where ASLR puts them) and its faults.
const stubsPerVP = 3

// stubSet is the stubs of a VP; it runs each address space in its own.
type stubSet struct {
	sm    *stubMachine
	idx   uint32
	mu    sync.Mutex // procs, for cancel and kill
	procs []*stubProc
	cur   *stubProc // the last to run
	tick  uint64
}

func (ss *stubSet) run(v *VCPU, p *ipVP) (*a64.Exception, error) {
	if s := ss.pick(v); s != ss.cur {
		p.syncX() // from the thread of the last
		p.syncV()
		p.vDirty = true
		ss.cur = s
	}
	return ss.cur.run(v, p)
}

func (ss *stubSet) getV(c *a64.CPU) error { return ss.cur.getV(c) }
func (ss *stubSet) getX(c *a64.CPU) error { return ss.cur.getX(c) }

// pick returns the stub for v's address space: the one that has it, else
// one whose address space is gone, a new one, or the one used least
// recently.
func (ss *stubSet) pick(v *VCPU) *stubProc {
	ss.tick++
	as := v.TLB
	if as == nil || ss.cur.as == as {
		ss.cur.used = ss.tick
		return ss.cur
	}
	var free, old *stubProc
	for _, s := range ss.procs {
		if s.as == as {
			s.used = ss.tick
			return s
		}
		if r, ok := s.as.(interface{ Released() bool }); free == nil && (s.as == nil || ok && r.Released()) {
			free = s
		}
		if old == nil || s.used < old.used {
			old = s
		}
	}
	if free == nil && len(ss.procs) < stubsPerVP {
		if s, err := ss.sm.start(ss.idx); err == nil {
			ss.mu.Lock()
			ss.procs = append(ss.procs, s)
			ss.mu.Unlock()
			free = s
		} else if stubTrace {
			fmt.Fprintf(os.Stderr, "stub: another for VP %d: %v\n", ss.idx, err)
		}
	}
	if free == nil {
		free = old
	}
	free.used = ss.tick
	return free
}

func (ss *stubSet) cancel() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	for _, s := range ss.procs {
		s.cancel()
	}
}

func (ss *stubSet) kill() {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	for _, s := range ss.procs {
		s.kill()
	}
	ss.procs = nil
}

// stubProc is one stub process and its thread.
type stubProc struct {
	stubMaps
	sm       *stubMachine
	idx      uint32
	stub     *winstub.Stub
	cancelEv windows.Handle // set by cancel
	ctx      *winstub.Context
	running  atomic.Bool

	owner     *ipVP  // the last to run; mappings belong to its address space
	as        TLBLog // that address space, where the vCPU has it
	used      uint64 // stubSet.tick when it last ran
	root      uint64
	shadowGen uint64
	tls       uint64 // TPIDR_EL0 of the thread
	tlsSet    bool
	ctxIs     bool   // ctx has the stopped thread's registers (ctxRegs)
	retryMap  uint64 // where the last fault for the kernel was

	views  map[uint64]uint64 // view's first page -> its end
	viewOf map[uint64]uint64 // page -> the first page of its view

	// System calls without debug events (stub_fast_windows_arm64.go).
	blkMem     sharedMem
	blk        []byte         // the stub's block
	bellEv     windows.Handle // set by the thread with a system call
	wakeEv     windows.Handle // set by bacon when it is done
	wins       [2]uint64      // the windows mapped
	winsMapped bool
	winViews   []uint64
	parked     *park // the thread waits in a system call
}

func (sm *stubMachine) start(idx uint32) (*stubProc, error) {
	var st *winstub.Stub
	var err error
	for try := 0; try < stubAttempts; try++ {
		if st, err = winstub.StartStub(stubRanges); err == nil {
			break
		}
		var taken *winstub.ErrTaken
		if !errors.As(err, &taken) {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("vm: start the stub: %w", err)
	}
	ev, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		st.Kill()
		return nil, err
	}
	p := &stubProc{sm: sm, idx: idx, stub: st, cancelEv: ev, ctx: winstub.NewContext(),
		views: map[uint64]uint64{}, viewOf: map[uint64]uint64{}}
	p.stubMaps.init(p, &sm.shadow, int(st.PID))
	if err := winstub.Split(st.Proc, stubTramp, blockSize); err != nil {
		p.kill()
		return nil, err
	}
	if err := winstub.MapView(sm.tramp, st.Proc, stubTramp, blockSize, 0, pageRX); err != nil {
		p.kill()
		return nil, err
	}
	if err := p.initBlock(); err != nil {
		p.kill()
		return nil, fmt.Errorf("vm: stub block: %w", err)
	}
	return p, nil
}

func (s *stubProc) kill() {
	s.stub.Kill()
	windows.CloseHandle(s.cancelEv)
	s.closeBlock()
}

// cancel makes the thread leave guest code (see ipMachine's cancel).
func (s *stubProc) cancel() {
	if s.running.Load() {
		windows.SetEvent(s.cancelEv)
	}
}

// The stubOS of a Windows stub.

func (s *stubProc) mappable(blk uint64) bool {
	return blk >= lowLo && blk < lowHi || blk >= highLo && blk < engineLo
}

func (s *stubProc) runUnmappable(c *a64.CPU) *a64.Exception {
	switch pc := c.PC; {
	case pc < lowLo:
		return c.RunWithin(0, lowLo)
	case pc >= lowHi && pc < highLo:
		return c.RunWithin(lowHi, highLo)
	case pc >= engineLo:
		return c.RunWithin(engineLo, ^uint64(0))
	}
	return nil
}

func winProt(prot int32) uint32 {
	switch {
	case prot&protExec != 0:
		return pageRX
	case prot&protWrite != 0:
		return pageRW
	case prot&protRead != 0:
		return pageReadOnly
	}
	return noAccess
}

// mapView maps a view of section at off over [lo, hi), a range of
// placeholders: as one view if it is one placeholder (or part of one),
// else a view for each page (each page that was mapped before is a
// placeholder of its own, or part of a larger one).
func (s *stubProc) mapView(sec windows.Handle, lo, hi, off uint64, prot int32) error {
	// What is mapped there goes first (macOS maps over it).
	for b := lo; b < hi; b += blockSize {
		if _, ok := s.viewOf[b]; ok {
			s.unmapRange(b, b+blockSize)
		}
	}
	if s.mapOneView(sec, lo, hi, off, prot) == nil {
		return nil
	}
	for b := lo; b < hi; b += blockSize {
		if err := s.mapOneView(sec, b, b+blockSize, off+(b-lo), prot); err != nil {
			for o := lo; o < b; o += blockSize {
				s.unmapView(o, o+blockSize)
			}
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: %v (%s; view %#x)\n", s.pid, err, winstub.Query(s.stub.Proc, b), s.viewOf[b])
			}
			return err
		}
	}
	return nil
}

func (s *stubProc) mapOneView(sec windows.Handle, lo, hi, off uint64, prot int32) error {
	proc := s.stub.Proc
	// A placeholder of its own: split off (where it is one already, the
	// split fails, and the view takes it as it is).
	winstub.Split(proc, lo, hi-lo)
	if err := winstub.MapView(sec, proc, lo, hi-lo, off, winProt(prot)); err != nil {
		return err
	}
	s.views[lo] = hi
	for b := lo; b < hi; b += blockSize {
		s.viewOf[b] = lo
	}
	return nil
}

func (s *stubProc) regionOf(mem *PhysMem, pa uint64) (base, end uint64, ok bool) {
	if _, ok := mem.sharedIndex(pa); ok {
		return mem.shared.base, mem.shared.base + mem.shared.size, true
	}
	end = mem.Base + mem.Size
	return mem.Base, end, pa >= mem.Base && pa < end
}

func (s *stubProc) mapRAM(lo, hi, pa uint64, prot int32) error {
	if _, ok := s.sm.mem.sharedIndex(pa); ok {
		if prot&protWrite != 0 {
			return errors.New("vm: the pages of the shared cache are read-only")
		}
		return s.mapView(s.sm.cache, lo, hi, s.sm.cacheOff+pa-s.sm.mem.shared.base, prot)
	}
	off := pa - RAMBase
	// A view for each chunk: each is a section.
	for lo < hi {
		i := off / commitChunk
		sec := windows.Handle(s.sm.sections[i].Load())
		if sec == 0 {
			return fmt.Errorf("vm: chunk %d has no memory", i)
		}
		n := min(hi-lo, (i+1)*commitChunk-off)
		if err := s.mapView(sec, lo, lo+n, off%commitChunk, prot); err != nil {
			return err
		}
		lo, off = lo+n, off+n
	}
	return nil
}

func (s *stubProc) mapShadow(blk, off uint64, prot int32) error {
	return s.mapView(s.sm.shadow.entry, blk, blk+blockSize, off, prot)
}

// unmapRange unmaps the views in [lo, hi). A view that extends beyond goes
// as a whole: its other pages are no longer mapped either.
func (s *stubProc) unmapRange(lo, hi uint64) {
	for b := lo; b < hi; b += blockSize {
		v, ok := s.viewOf[b]
		if !ok {
			continue
		}
		end := s.views[v]
		s.unmapView(v, end)
		for o := v; o < end; o += blockSize {
			if o < lo || o >= hi {
				delete(s.mapped, o)
				delete(s.ramOf, o)
			}
		}
	}
}

func (s *stubProc) unmapView(v, end uint64) {
	winstub.UnmapView(s.stub.Proc, v)
	delete(s.views, v)
	for o := v; o < end; o += blockSize {
		delete(s.viewOf, o)
	}
}

func (s *stubProc) unmapAll() {
	for v, end := range s.views {
		s.unmapView(v, end)
	}
	clear(s.mapped)
	clear(s.ramOf)
}

// protect changes the protection of [lo, lo+size) a view at a time
// (VirtualProtectEx does not cross views). A page it fails for is
// unmapped: it must not stay more accessible than it should be.
func (s *stubProc) protect(lo, size uint64, prot int32) {
	hi := lo + size
	for b := lo; b < hi; {
		v, ok := s.viewOf[b]
		if !ok {
			b += blockSize
			continue
		}
		end := min(s.views[v], hi)
		if err := winstub.Protect(s.stub.Proc, b, end-b, winProt(prot)); err != nil {
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: %v\n", s.pid, err)
			}
			for o := b; o < end; o += blockSize {
				delete(s.mapped, o)
				delete(s.ramOf, o)
			}
			s.unmapRange(b, end)
		}
		b = end
	}
}

func (s *stubProc) guestOf(b uint64) (uint64, bool)          { return b, false }
func (s *stubProc) aliasRanges(r [][2]uint64) [][2]uint64    { return r }
func (s *stubProc) insnAt(p *ipVP, pc uint64) (uint32, bool) { return guestInsn(p, pc) }

func setVInto(c *a64.CPU, ctx *winstub.Context) uint32 {
	ctx.V, ctx.Fpcr, ctx.Fpsr = c.V, uint32(c.FPCR), uint32(c.FPSR)
	return winstub.CtxFloat
}

// shadowInsn reads the instruction the stub has at va.
func (s *stubProc) shadowInsn(va uint64) (uint32, bool) {
	var b [4]byte
	var n uintptr
	if err := windows.ReadProcessMemory(s.stub.Proc, uintptr(va), &b[0], 4, &n); err != nil || n != 4 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b[:]), true
}

// prepare brings the mappings up to date for p's address space.
func (s *stubProc) prepare(v *VCPU, p *ipVP) {
	g := s.shadow.generation()
	same := s.root == p.bus.root && s.shadowGen == g
	if v.TLB != nil {
		// Its log tells what changed since the mappings were made, by
		// whichever vCPU, while another stub ran this one.
		same = same && s.as == v.TLB
	} else {
		same = same && s.owner == p
	}
	if !same {
		s.unmapAll()
		s.owner, s.root, s.as, s.shadowGen = p, p.bus.root, v.TLB, g
	} else if p.needFlush || s.gen != v.FlushGen {
		s.flushRanges(v, p)
	}
	p.needFlush = false
	s.gen = v.FlushGen
	s.mapWindows(v)
}

// getV reads the vector registers, FPCR and FPSR of the stopped thread.
func (s *stubProc) getV(c *a64.CPU) error {
	if err := winstub.GetContext(s.stub.Thread, s.ctx, winstub.CtxFloat); err != nil {
		return fmt.Errorf("vm: stub vector registers: %w", err)
	}
	c.V, c.FPCR, c.FPSR = s.ctx.V, uint64(s.ctx.Fpcr), uint64(s.ctx.Fpsr)
	return nil
}

func toContext(c *a64.CPU, ctx *winstub.Context) {
	ctx.X = [31]uint64(c.X[:31])
	ctx.Sp, ctx.Pc, ctx.Cpsr = c.SP, c.PC, uint32(c.NZCV&0xF000_0000)
}

// sameRegs reports whether ctx holds c's registers (toContext; the other
// bits of CPSR are Windows', but for SS).
func sameRegs(c *a64.CPU, ctx *winstub.Context) bool {
	return ctx.X == [31]uint64(c.X[:31]) && ctx.Sp == c.SP && ctx.Pc == c.PC && ctx.Cpsr&(0xF000_0000|ss) == uint32(c.NZCV&0xF000_0000)
}

// loadX reads the stopped thread's registers into c.
func (s *stubProc) loadX(c *a64.CPU) error {
	if err := winstub.GetContext(s.stub.Thread, s.ctx, ctxRegs); err != nil {
		return fmt.Errorf("vm: stub state: %w", err)
	}
	s.ctxIs = true
	fromContext(s.ctx, c)
	return nil
}

// getX implements nativeRunner: the thread is stopped at a fault (xStale).
func (s *stubProc) getX(c *a64.CPU) error {
	pc := c.PC
	if err := s.loadX(c); err != nil {
		return err
	}
	if c.PC != pc {
		return fmt.Errorf("%w: at %#x, not at its fault at %#x", errStubBroken, c.PC, pc)
	}
	return nil
}

// stubEagerRegs reads the registers at every stop (BACON_STUB_EAGER_REGS=1),
// for diagnosis.
var stubEagerRegs = os.Getenv("BACON_STUB_EAGER_REGS") != ""

// resume lets the stopped thread go on.
func (s *stubProc) resume() error {
	s.ctxIs = false
	return s.stub.Go()
}

func fromContext(ctx *winstub.Context, c *a64.CPU) {
	copy(c.X[:31], ctx.X[:])
	c.SP, c.PC, c.NZCV = ctx.Sp, ctx.Pc, uint64(ctx.Cpsr)&0xF000_0000
}

const ctxRegs = winstub.CtxControl | winstub.CtxInteger | winstub.CtxX18

// setTLS sets the thread's TPIDR_EL0 to tls: it runs the trampoline.
func (s *stubProc) setTLS(tls uint64) error {
	s.ctx.Pc, s.ctx.X[0] = stubTramp, tls
	s.ctx.Cpsr &^= ss
	if err := winstub.SetContext(s.stub.Thread, s.ctx, winstub.CtxControl|winstub.CtxInteger); err != nil {
		return err
	}
	if err := s.resume(); err != nil {
		return err
	}
	for {
		ev, _, err := s.stub.Await(-1)
		if err != nil {
			return err
		}
		if ev.Code == winstub.StatusBreakpoint && ev.Addr == stubTramp+4 {
			s.tls, s.tlsSet = tls, true
			return nil
		}
		return fmt.Errorf("vm: stub trampoline: exception %#x at %#x", ev.Code, ev.Addr)
	}
}

var errStubBroken = errors.New("vm: the stub's thread stopped unexpectedly")

// run runs p's guest code natively until something for the kernel.
func (s *stubProc) run(v *VCPU, p *ipVP) (*a64.Exception, error) {
	c := &p.cpu
	canceled := &a64.Exception{Kind: a64.ExcCanceled}
	s.running.Store(true)
	defer s.running.Store(false)
	waiting := false // the thread runs: wait for it
	// The thread may wait in the system call the kernel just did. Its
	// windows stay where they are until it is out of them (prepare may
	// move them).
	if s.parked != nil {
		switch {
		case c.TakeCancel():
			return canceled, nil
		case s.simpleReturn(p):
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: return %#x\n", s.pid, c.X[0])
			}
			s.prepare(v, p) // before the thread goes on: the call may have unmapped
			if err := s.finishCall(c.X[0]); err != nil {
				return nil, err
			}
			waiting = true
		default:
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: not simple: pc %#x (site %#x) same p %v\n", s.pid, c.PC, s.parked.site, s.parked.p == p)
			}
			if s.parked.p == p {
				p.syncV()
			}
			if err := s.stopCall(); err != nil {
				return nil, err
			}
			p.vDirty = true // the thread's were the call's
		}
	}
	s.prepare(v, p)
	if s.retryMap != 0 {
		// The kernel has dealt with the fault there (a page filled in, a
		// copy on write): map the block now rather than at the next fault.
		s.mapBlock(v, p, s.retryMap, s.retryMap&^blockMask == c.PC&^blockMask)
		s.retryMap = 0
	}
	quick := false // the thread stopped at a fault that mapAlone dealt with
	for {
		if quick {
			if err := s.resume(); err != nil {
				return nil, fmt.Errorf("vm: resume the stub: %w", err)
			}
		} else if !waiting {
			// Not while the thread is in a window (at a fault there that
			// was dealt with): its registers are the window's, not the
			// guest's, whose are in the stub's block. Taken so, they
			// would be the guest's context, and go on in another stub with
			// that stub's block. The thread goes on, and stops for the
			// cancel once it is out (wait).
			if !inWindows(s.wins, c.PC) && c.TakeCancel() {
				return canceled, nil
			}
			if p.xStale && (p.vDirty || !s.tlsSet || s.tls != c.TPIDR) {
				p.syncX() // the context is set
			}
			if !s.tlsSet || s.tls != c.TPIDR {
				if err := s.setTLS(c.TPIDR); err != nil {
					return nil, fmt.Errorf("vm: stub TLS: %w", err)
				}
			}
			flags := uint32(ctxRegs)
			if p.vDirty {
				p.syncV()
				flags |= setVInto(c, s.ctx)
				p.vDirty = false
			}
			// The kernel often leaves them as they were (a fault it dealt
			// with): the thread has them still. (SetThreadContext costs
			// as much as the round trip; 50 µs on a CI runner.)
			if p.xStale {
				// Not looked at: the thread has them.
			} else if !s.ctxIs || flags != ctxRegs || !sameRegs(c, s.ctx) {
				toContext(c, s.ctx)
				if err := winstub.SetContext(s.stub.Thread, s.ctx, flags); err != nil {
					return nil, fmt.Errorf("vm: resume the stub: %w", err)
				}
			}
			if err := s.resume(); err != nil {
				return nil, fmt.Errorf("vm: resume the stub: %w", err)
			}
		}
		waiting, quick = false, false
		ev, err := s.wait(c, p)
		if err != nil {
			return nil, fmt.Errorf("vm: wait for the stub: %w", err)
		}
		if ev == nil {
			// A system call: the thread waits in the window.
			s.vFromBlock(p)
			return &a64.Exception{Kind: a64.ExcSVC}, nil
		}
		if s.mapAlone(v, p, ev) {
			quick = true
			continue
		}
		p.vStale = true
		if !stubEagerRegs && (ev.Code == winstub.StatusAccessViol || ev.Code == winstub.StatusInPageError) && !inWindows(s.wins, ev.Addr) {
			// A fault: the kernel may only need where it was (a page to
			// fill in, a copy on write), and the thread then goes on with
			// its registers as they are. They stay there until something
			// wants them (syncX): GetThreadContext costs as much as the
			// round trip here, and 50 µs on a CI runner.
			c.PC = ev.Addr
			p.xStale = true
		} else {
			if err := s.loadX(c); err != nil {
				return nil, err
			}
			p.xStale = false
		}
		var e stubExc
		switch ev.Code {
		case winstub.StatusSingleStep:
			// Stopped for a cancel (wait).
			c.TakeCancel()
			return canceled, nil
		case winstub.StatusAccessViol, winstub.StatusInPageError:
			e = stubExc{kind: excFault, addr: ev.Info[1], acc: accRead}
			switch ev.Info[0] {
			case 1:
				e.acc = accWrite
			case 8:
				e.acc = accExec
			}
		case winstub.StatusBreakpoint:
			c.PC = ev.Addr // Windows reports it past the brk
			e.kind = excTrap
		case winstub.StatusIllegalInsn, winstub.StatusPrivInsn, winstub.StatusDatatypeMis:
			c.PC = ev.Addr
			e.kind = excIllegal
			if w, ok := s.shadowInsn(ev.Addr); ok && w == insnBrkRewritten {
				e.kind = excTrap // what svc or MSR TPIDR_EL0 became
			}
		default:
			return nil, fmt.Errorf("%w: exception %#x at %#x (%#x; sp %#x lr %#x)", errStubBroken, ev.Code, ev.Addr, ev.Info, c.SP, c.X[30])
		}
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: exc %#x pc %#x info %#x sp %#x lr %#x x0-7 %#x tls %#x\n", s.pid, ev.Code, c.PC, ev.Info, c.SP, c.X[30], c.X[:8], c.TPIDR)
		}
		if e.kind == excTrap && !inWindows(s.wins, c.PC) {
			if done, err := s.tlsTrap(p); err != nil {
				return nil, err
			} else if done {
				waiting = true // it runs
				continue
			}
		}
		var x *a64.Exception
		if inWindows(s.wins, c.PC) {
			x, err = s.handleInWindow(v, p, e)
		} else {
			x, err = s.handleExc(v, p, e)
		}
		if x != nil && (x.Kind == a64.ExcDataAbort || x.Kind == a64.ExcInstAbort) {
			s.retryMap = x.Addr
		}
		if err != nil || x != nil {
			return x, err
		}
	}
}

// tlsTrap deals with an MSR TPIDR_EL0 that trapped, if a window reaches
// it: the thread goes on at once in a slot that runs the MSR itself
// (fastWin.tlsSlot), and bacon knows the value.
func (s *stubProc) tlsTrap(p *ipVP) (bool, error) {
	c := &p.cpu
	orig, ok := guestInsn(p, c.PC)
	if !ok || orig&^31 != 0xD51BD040 || !s.winsMapped {
		return false, nil
	}
	w, ok := window(s.wins, c.PC)
	if !ok {
		return false, nil
	}
	off, ok := s.sm.fast.tlsSlot(int64(c.PC)-int64(w), orig)
	if !ok {
		return false, nil
	}
	tls := uint64(0)
	if rt := orig & 31; rt != 31 {
		tls = c.X[rt]
	}
	c.TPIDR, c.PC = tls, c.PC+4
	flags := uint32(ctxRegs)
	if p.vDirty {
		p.syncV()
		flags |= setVInto(c, s.ctx)
		p.vDirty = false
	}
	toContext(c, s.ctx)
	s.ctx.Pc = w + uint64(off)
	if err := winstub.SetContext(s.stub.Thread, s.ctx, flags); err != nil {
		return false, fmt.Errorf("vm: resume the stub: %w", err)
	}
	if err := s.resume(); err != nil {
		return false, fmt.Errorf("vm: resume the stub: %w", err)
	}
	s.tls, s.tlsSet = tls, true
	return true, nil
}

// mapAlone deals with an access violation that mapping a block is all it
// needs (most of them), without the thread's registers: reading and writing
// them costs as much as the debug event. The thread's state stays as it
// stopped.
func (s *stubProc) mapAlone(v *VCPU, p *ipVP, ev *winstub.Event) bool {
	if ev.Code != winstub.StatusAccessViol || p.cpu.CancelPending() || inWindows(s.wins, ev.Addr) {
		return false
	}
	addr, need := ev.Info[1], a64.PermRead
	switch ev.Info[0] {
	case 1:
		need = a64.PermWrite
	case 8:
		need = a64.PermExec
	}
	if _, perm, ok := walkPA(p.bus.mem, p.bus.root, addr); !ok || perm&need != need {
		return false // the guest's own fault: for the kernel
	}
	if ok, fault := s.mapBlock(v, p, addr, need == a64.PermExec); !ok || fault != 0 {
		return false
	}
	if need == a64.PermExec && s.mapped[addr&^blockMask]&protExec == 0 {
		return false // code in a block mapped as data: interpreted
	}
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub %d: exc %#x pc %#x info %#x: mapped %#x as %d\n", s.pid, ev.Code, ev.Addr, ev.Info, addr&^blockMask, s.mapped[addr&^blockMask])
	}
	return true
}

// How long a thread that a cancel stopped in a window goes on before it is
// stopped again (settleFor), and how long a single step may take before it
// is armed again (stepFor): one armed while the thread is in an NT system
// call can be lost.
const (
	settleFor = time.Millisecond
	stepFor   = 5 * time.Millisecond
)

// wait waits for the thread's next exception, or for its system call (nil:
// taken into c). A cancel makes the thread single-step, so that it stops at
// the next instruction (or at an exception it was raising, which comes
// first). Stopped so in a window, on its way into or out of a system call,
// it goes on for a while: until it is out, or has rung. The cancel stays
// pending in c until run takes it.
func (s *stubProc) wait(c *a64.CPU, p *ipVP) (*winstub.Event, error) {
	var bell []windows.Handle
	if s.blk != nil {
		bell = []windows.Handle{s.bellEv}
	}
	withCancel := append(bell[:len(bell):len(bell)], s.cancelEv)
	// A cancel that run left pending (the thread was in a window) stops it
	// soon, though its event was taken.
	stepping, settling := false, c.CancelPending()
	for {
		timeout, extra := time.Duration(-1), withCancel
		switch {
		case stepping:
			timeout, extra = stepFor, bell
		case settling:
			timeout = settleFor
		}
		ev, i, err := s.stub.Await(timeout, extra...)
		switch {
		case err != nil:
			return nil, err
		case ev != nil && ev.Code == winstub.StatusSingleStep:
			stepping = false
			if inWindows(s.wins, ev.Addr) || !c.CancelPending() {
				// Not where the thread can stop for a cancel, or for none
				// (a step armed before, which came late): it goes on.
				if err := s.unstep(); err != nil {
					return nil, err
				}
				settling = c.CancelPending()
				if s.takeCall(c, p) {
					return nil, nil
				}
				continue
			}
			return ev, nil
		case ev != nil:
			return ev, nil
		case i < 0 || extra[i] == s.cancelEv:
			// A cancel, or the time to stop the thread (again).
			if c.CancelPending() {
				if err := s.armStep(true); err != nil {
					return nil, err
				}
				stepping, settling = true, false
			}
		case extra[i] == s.bellEv:
			if s.takeCall(c, p) {
				if stepping {
					// The step has not come: it must not come later.
					if err := s.armStep(false); err != nil {
						return nil, err
					}
				}
				return nil, nil
			}
		}
	}
}

// unstep lets the thread, stopped for a single step, go on.
func (s *stubProc) unstep() error {
	ctx := winstub.NewContext()
	t := s.stub.Thread
	if err := winstub.GetContext(t, ctx, winstub.CtxControl); err != nil {
		return err
	}
	ctx.Cpsr &^= ss
	if err := winstub.SetContext(t, ctx, winstub.CtxControl); err != nil {
		return err
	}
	return s.resume()
}

// armStep sets (or clears) PSTATE.SS of the running thread.
func (s *stubProc) armStep(on bool) error {
	t := s.stub.Thread
	if err := winstub.SuspendThread(t); err != nil {
		return err
	}
	s.ctxIs = false
	ctx := winstub.NewContext()
	err := winstub.GetContext(t, ctx, winstub.CtxControl)
	if err == nil {
		ctx.Cpsr &^= ss
		if on {
			ctx.Cpsr |= ss
		}
		err = winstub.SetContext(t, ctx, winstub.CtxControl)
	}
	if rerr := winstub.ResumeThread(t); err == nil {
		err = rerr
	}
	return err
}
