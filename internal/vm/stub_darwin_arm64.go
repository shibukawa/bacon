package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/mach"
	"github.com/shibukawa/bacon/internal/pcache"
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

const shadowSize = 256 << 20 // the rewritten copies of code

// stubSpan is where guest memory can be mapped in a stub.
var stubSpan = [2]uint64{stubLow, stubHigh}

// sharedMem is memory that stubs map: a memory entry.
type sharedMem = mach.Port

// newSharedMem makes size bytes of memory to share with stubs, and maps it
// here.
func newSharedMem(size uint64) (sharedMem, []byte, error) {
	e, err := mach.NewMemoryEntry(size)
	if err != nil {
		return 0, nil, err
	}
	b, err := mach.MapLocal(e, 0, size)
	if err != nil {
		mach.Deallocate(e)
		return 0, nil, err
	}
	return e, b, nil
}

func freeSharedMem(e sharedMem, b []byte) {
	mach.UnmapLocal(b)
	mach.Deallocate(e)
}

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
	mem    *PhysMem
	shared mach.Port // memory entry of the shared page cache's data, read-only; or 0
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
	sm := &stubMachine{path: path, ram: ram, mem: mem, procs: make([]*stubProc, cfg.VCPU), xlateDir: cfg.XlateCache}
	if c := cfg.Shared; c != nil && c.Unit() == pcache.BlockSize {
		// The stubs map the cache's blocks from a memory entry that lets
		// them only read: guest code that reaches vm_protect in the stub
		// cannot make them writable. Code is never run from them as it
		// is: the stub runs a rewritten copy (stubMaps.mapBlock).
		host, size := c.DataHost()
		if e, err := mach.MemoryEntryOf(uint64(host), size, mach.ProtRead); err == nil {
			if mem.attachShared(c, 1<<40, func(uintptr, uint64, uint64, uint32) error { return nil }); mem.shared != nil {
				sm.shared = e
			} else {
				mach.Deallocate(e)
			}
		}
	}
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
		if err := sm.fast.init(fastCommon()); err != nil {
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
	if sm.shared != 0 {
		mach.Deallocate(sm.shared)
	}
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

	stubMaps
	owner     *ipVP // the last to run; mappings belong to its address space
	root      uint64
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
	p := &stubProc{sm: sm, idx: idx, stub: s, port: port}
	p.stubMaps.init(p, &sm.shadow, s.PID)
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
	if s.xl != nil && s.owner == p && s.root == p.bus.root && xlateOf(v.TLB) != s.xl {
		// A debugger changed the program's code: it goes on without the
		// translation, in which the thread may still wait.
		if s.parked != nil {
			if s.parked.p == p {
				p.syncV()
			}
			s.retire()
		}
		s.unmapAll()
		s.xl, s.xlMapped = nil, false
	}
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

// The stubOS of a Mac's stub.

func (s *stubProc) mappable(blk uint64) bool {
	return blk >= stubLow && blk+blockSize <= stubHigh && !inWindows(s.wins, blk) && !(s.xl != nil && inXlate(blk))
}

func (s *stubProc) runUnmappable(c *a64.CPU) *a64.Exception {
	if c.PC >= stubLow && c.PC < stubHigh {
		return nil
	}
	return c.RunOutside(stubLow, stubHigh)
}

func (s *stubProc) regionOf(mem *PhysMem, pa uint64) (base, end uint64, ok bool) {
	if _, ok := mem.sharedIndex(pa); ok {
		return mem.shared.base, mem.shared.base + mem.shared.size, true
	}
	end = mem.Base + mem.Size
	return mem.Base, end, pa >= mem.Base && pa < end
}

func (s *stubProc) mapRAM(lo, hi, pa uint64, prot int32) error {
	if mem := s.sm.mem; s.sm.shared != 0 && mem.shared != nil && pa >= mem.shared.base && pa < mem.shared.base+mem.shared.size {
		if prot != protRead {
			return errors.New("vm: the pages of the shared cache are only read")
		}
		_, err := mach.Map(s.stub.Task, lo, hi-lo, mach.Fixed|mach.Overwrite, s.sm.shared, pa-mem.shared.base, prot, mach.ProtRead)
		return err
	}
	off := pa - RAMBase
	_, err := mach.Map(s.stub.Task, lo, hi-lo, mach.Fixed|mach.Overwrite, s.sm.ram, off, prot, mach.ProtRead|mach.ProtWrite)
	return err
}

func (s *stubProc) mapShadow(blk, off uint64, prot int32) error {
	_, err := mach.Map(s.stub.Task, blk, blockSize, mach.Fixed|mach.Overwrite, s.sm.shadow.entry, off, prot, mach.ProtRead|mach.ProtExec)
	return err
}

func (s *stubProc) protect(lo, size uint64, prot int32) { mach.Protect(s.stub.Task, lo, size, prot) }

func (s *stubProc) guestOf(b uint64) (uint64, bool) {
	if b >= xlate.AliasBase && b < aliasEnd {
		return b - xlate.AliasBase, true
	}
	return b, false
}

// aliasRanges: memory below 4 GB is mapped at its alias for a translated
// program.
func (s *stubProc) aliasRanges(ranges [][2]uint64) [][2]uint64 {
	if s.xl != nil {
		for _, r := range ranges {
			if r[0] < 1<<32 {
				ranges = append(ranges, [2]uint64{r[0] + xlate.AliasBase, min(r[1], 1<<32) + xlate.AliasBase})
			}
		}
	}
	return ranges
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
	clear(s.copyAt)
	s.winsMapped = false
	s.xlMapped = false // mapped again by prepare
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
	// TerminateThread takes the right: releasing the name again would
	// release whatever right it names by then, such as another stub's
	// thread or an exception's reply port.
	mach.TerminateThread(s.thread)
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
			s.mapBlock(v, p, s.retryMap, s.retryMap&^blockMask == c.PC&^blockMask)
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
				s.toGuest(c, p)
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
			s.toGuest(c, p)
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
		return s.handleExc(v, p, stubExc{kind: excTrap})
	case mach.ExcBadAccess:
		// The exception carries the address but not the kind of access
		// (thread_get_state of the exception state can fail while the
		// thread is being stopped).
		return s.handleExc(v, p, stubExc{kind: excFault, addr: s.exc.Code[1]})
	case mach.ExcBadInstruction, mach.ExcArithmetic:
		return s.handleExc(v, p, stubExc{kind: excIllegal})
	}
	return nil, fmt.Errorf("%w: exception %d at %#x (codes %#x %#x)", errStubBroken, s.exc.Type, c.PC, s.exc.Code[0], s.exc.Code[1])
}

// rewriteCode turns svc and MSR TPIDR_EL0 into breakpoints, and MRS
// TPIDR_EL0 into MRS TPIDRRO_EL0 (where the stub keeps the guest's TLS).
// svc, if not nil, gives a branch to the svc's slot instead (fastWin);
// branch, a branch to a thunk for an indirect branch (thunkFor).
func rewriteCode(b []byte, svc func(off int) (uint32, bool), branch func(off int, w uint32) (uint32, bool)) {
	le := binary.LittleEndian
	for i := 0; i+4 <= len(b); i += 4 {
		w := le.Uint32(b[i:])
		if branch != nil && w&0xFF9FFC1F == 0xD61F0000 { // BR, BLR, RET
			if to, ok := branch(i, w); ok {
				le.PutUint32(b[i:], to)
				continue
			}
		}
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

// getX implements nativeRunner: registers are always read here (ipVP.xStale
// is never set).
func (s *stubProc) getX(c *a64.CPU) error { return nil }
