package vm

// The KVM part of an x86-64 machine (see vm_amd64.go).
//
// KVM cannot make guest exceptions exit to the host; they go through the
// guest's IDT. So the top 512 GB of every address space (PML4 entry 511,
// supervisor only) hold a ring-0 stub: IDT, GDT, a TSS and a stack per VP,
// and the code of amd64.StubCode, whose entries exit with "out VECTOR, al".
// SYSCALL (EFER.SCE set, LSTAR at the stub's entry) goes to ring 0 directly
// and exits the same way, with one VM exit instead of the two of a #UD,
// which KVM on AMD always intercepts and emulates first.
// The user state is then in the iretq frame on the VP's stack, the other
// general purpose registers are in the run structure that KVM synchronizes
// at each exit and entry. A stopped VP is in one of two states:
//
//   - in the stub (the usual case, after every trap): RIP at the stub's
//     return path with RSP at the frame's error code. The user's RIP, RSP and
//     RFLAGS are in the frame; the next Run returns to user mode, loading CR3
//     on the way if the scratch slots ask for it (SetRoot, TLB flushes).
//   - in user mode (inUser), when a cancel stopped it there: everything is in
//     the run structure. A Run that must load CR3 first moves it into the
//     stub (enterStub).
//
// Cancel sets the run structure's immediate_exit and sends the VP's thread
// SIGURG (which the Go runtime tolerates at any time), so that KVM_RUN
// returns EINTR whether the thread is about to enter the guest or in it.
//
// Without /dev/kvm (or with BACON_BACKEND=ptrace), the machine runs guest code
// in traced processes instead (sysemu_linux.go); se and stub are then set
// and every method below hands over to the se* version.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/amd64"
	"github.com/shibukawa/bacon/internal/kvm"
)

// Layout of the stub in the guest's virtual address space.
const (
	kernelVA  = 0xFFFF_FFFF_C000_0000
	stubVA    = kernelVA          // code page
	idtVA     = kernelVA + 0x1000 // IDT page
	perVPVA   = kernelVA + 0x10_0000
	perVPSize = 0x2000 // per VP: a page with the TSS and the GDT, the stack page
	gdtOff    = 0x800  // of the GDT in the VP's first page

	// rsp0Off is RSP0 within the stack page.
	rsp0Off = 0x1000 - amd64.ScratchSize

	// tssGPA is the guest physical range (three pages, below RAM) that
	// Intel's real mode emulation needs; it is never used.
	tssGPA = RAMBase - 0x4000
)

func vpVA(i uint32) uint64   { return perVPVA + uint64(i)*perVPSize }
func rsp0VA(i uint32) uint64 { return vpVA(i) + 0x1000 + rsp0Off }

// userFlags are the RFLAGS bits that user mode may set (Linux FIX_EFLAGS
// and ID); IF is always set. In particular IOPL stays 0, so that only the
// stub can execute OUT.
const userFlags = 0x250DD5

type machState struct {
	vm      *kvm.VM
	cpuid   []kvm.CPUIDEntry
	avx     bool
	ktabs   *amd64.Tables
	stackPA []uint64 // per VP: the ring-0 stack page
	vpPA    []uint64 // per VP: the page with its TSS, GDT and fast path area
	codePA  uint64   // the stub's code page
	idtPA   uint64
	lstar   uint64 // the SYSCALL entry: the fast path
	vps     []kvmVP
	vpMu    sync.Mutex // creating vCPUs
	slots   slotTable
	// tscOff: each vCPU gets TSC offset 0 (kvm.CapVCPUAttributes), so the
	// guest's TSC is the host's; tscBroken if that failed for one.
	tscOff    bool
	tscBroken atomic.Bool

	se *seMachine // running without KVM
}

type kvmVP struct {
	c   atomic.Pointer[kvm.VCPU] // created on first use
	tid atomic.Int32             // thread that has the VP bound, 0 if none
}

type vpState struct {
	c        *kvm.VCPU
	stack    []byte     // host view of the VP's ring-0 stack page
	inUser   bool       // stopped in user mode, not in the stub
	xsave    *kvm.Xsave // for GetRegs and SetRegs, with AVX
	canceled bool       // a cancel came while an exception was being reported
	wantRoot uint64     // CR3 for the next Run (SetRoot)

	stub *seStub // running without KVM
	fast []byte  // the VP's area of the fast path (fast_linux_amd64.go)
}

// slotTable hands out KVM memory slots for windows.
type slotTable struct {
	mu    sync.Mutex
	next  uint32
	free  []uint32
	byGPA map[uint64]uint32
}

const (
	slotRAM    = 0
	slotShared = 1
	slotFirst  = 2 // of the windows
)

// NewMachine uses KVM if it can and runs without it otherwise: under
// systrap, or ptrace if that cannot work. The environment variable
// BACON_BACKEND (kvm, systrap or ptrace) makes the choice.
func NewMachine(cfg Config) (*Machine, error) {
	switch b := os.Getenv("BACON_BACKEND"); b {
	case "kvm":
		return newKVMMachine(cfg)
	case "systrap":
		return newSEMachine(cfg, true)
	case "ptrace":
		return newSEMachine(cfg, false)
	case "":
		if kerr := kvm.Open(); kerr != nil {
			m, err := newSEMachine(cfg, true)
			if err != nil {
				m, err = newSEMachine(cfg, false)
			}
			if err != nil {
				return nil, fmt.Errorf("%w; without KVM: %w", kerr, err)
			}
			return m, nil
		}
		return newKVMMachine(cfg)
	default:
		return nil, fmt.Errorf("BACON_BACKEND=%s: not kvm, systrap or ptrace", b)
	}
}

// Backend names what runs the guest's code: "kvm", "systrap" or "ptrace".
func (m *Machine) Backend() string {
	switch {
	case m.se == nil:
		return "kvm"
	case m.se.st != nil:
		return "systrap"
	}
	return "ptrace"
}

func newKVMMachine(cfg Config) (*Machine, error) {
	if err := kvm.Open(); err != nil {
		return nil, err
	}
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	if n := kvm.Check(kvm.CapMaxVCPUs); n > 0 && cfg.VCPU > uint32(n) {
		cfg.VCPU = uint32(n)
	}
	cpuid, err := kvm.SupportedCPUID()
	if err != nil {
		return nil, err
	}
	bits := physBits(cpuid)
	cpuid, avx := vectorCPUID(cpuid, !cfg.NoAVX)
	if RAMBase+cfg.RAM > 1<<bits {
		return nil, fmt.Errorf("RAM %d exceeds %d physical address bits", cfg.RAM, bits)
	}
	v, err := kvm.NewVM()
	if err != nil {
		return nil, err
	}
	if err := v.SetTSSAddr(tssGPA); err != nil {
		v.Close()
		return nil, fmt.Errorf("kvm: TSS address: %w", err)
	}
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		v.Close()
		return nil, err
	}
	// One slot for all of RAM: what is not committed is PROT_NONE in the
	// host, and the guest's page tables never point there.
	if err := v.SetMemory(slotRAM, 0, RAMBase, cfg.RAM, mem.HostAddr()); err != nil {
		mem.Close()
		v.Close()
		return nil, err
	}
	m := &Machine{
		machState: machState{vm: v, cpuid: cpuid, avx: avx, vps: make([]kvmVP, cfg.VCPU), tscOff: kvm.Check(kvm.CapVCPUAttributes) > 0},
		Mem:       mem,
	}
	m.slots = slotTable{next: slotFirst, byGPA: map[uint64]uint32{}}
	top := uint64(1) << bits
	if cfg.Shared != nil {
		// The cache as a whole is one read-only slot; KVM maps its pages
		// when the guest touches them, so mapping chunks has nothing to do.
		mem.attachShared(cfg.Shared, top, func(uintptr, uint64, uint64, uint32) error { return nil })
		if s := mem.shared; s != nil {
			if err := v.SetMemory(slotShared, kvm.MemReadonly, s.base, s.size, s.host); err != nil {
				m.Close()
				return nil, err
			}
		}
	}
	mem.setWindowHooks(m.mapWindow, m.unmapWindow, top)
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

// physBits returns the guest's physical address width (CPUID 0x80000008).
func physBits(cpuid []kvm.CPUIDEntry) uint {
	for _, e := range cpuid {
		if e.Function == 0x8000_0008 {
			if b := uint(e.EAX & 0xFF); b >= 36 && b <= 52 {
				return b
			}
		}
	}
	return 36
}

// HasAVX reports whether the guest can use AVX.
func (m *Machine) HasAVX() bool { return m.avx }

// GuestTSC reports whether the guest reads the host's TSC (HostTSC), so that
// a vDSO can tell the time from it: in a stub without KVM it runs on the
// host, and KVM's vCPUs get offset 0.
func (m *Machine) GuestTSC() bool { return m.se != nil || m.tscOff && !m.tscBroken.Load() }

// HostCPUID reports whether the guest's CPUID is the host's, unfiltered: a
// stub without KVM where CPUID cannot fault, or the ptrace backend.
func (m *Machine) HostCPUID() bool { return m.se != nil && !m.se.cpuid }

// vectorCPUID removes from the CPUID leaves the vector extensions whose
// registers the guest cannot use: all but SSE, and AVX if the CPU has it and
// want is set, which it reports. XCR0 of the guest enables only what is
// left, so the leaves of XSAVE say so too.
func vectorCPUID(cpuid []kvm.CPUIDEntry, want bool) ([]kvm.CPUIDEntry, bool) {
	avx := false
	for _, e := range cpuid {
		if e.Function == 0xD && e.Index == 0 {
			avx = want && e.EAX&xcr0AVX == xcr0AVX
		}
	}
	out := make([]kvm.CPUIDEntry, 0, len(cpuid))
	for _, e := range cpuid {
		if e.Function == 0xD { // XSAVE: the components and their sizes
			switch {
			case !avx || e.Index > 2:
				continue
			case e.Index == 0:
				e.EAX, e.EBX, e.ECX, e.EDX = xcr0AVX, XsaveSize, XsaveSize, 0
			case e.Index == 1:
				e.EAX &^= bit(3, 4) // XSAVES, XFD
				e.EBX, e.ECX, e.EDX = 0, 0, 0
			}
		}
		if hideVector(&e, avx) {
			out = append(out, e)
		}
	}
	return out, avx
}

func bit(n ...uint) (m uint32) {
	for _, i := range n {
		m |= 1 << i
	}
	return m
}

// hideVector clears in a CPUID leaf the features that need more vector
// registers than SSE and AVX (AVX-512, AMX, AVX10, APX), and those that
// need AVX if avx is false. It reports false for a leaf that only describes
// such features, which the guest must not see at all. Leaf 0xD is left as
// it is.
func hideVector(e *kvm.CPUIDEntry, avx bool) bool {
	// hide clears bits that need more than AVX, and others without AVX.
	hide := func(reg *uint32, more, needAVX uint32) {
		*reg &^= more
		if !avx {
			*reg &^= needAVX
		}
	}
	switch e.Function {
	case 1:
		hide(&e.ECX, 0, bit(12, 26, 27, 28, 29)) // FMA XSAVE OSXSAVE AVX F16C
	case 7:
		switch e.Index {
		case 0:
			// MPX; AVX512 F DQ IFMA PF ER CD BW VL
			hide(&e.EBX, bit(14, 16, 17, 21, 26, 27, 28, 30, 31), bit(5)) // AVX2
			// AVX512 VBMI VBMI2 VNNI BITALG VPOPCNTDQ
			hide(&e.ECX, bit(1, 6, 11, 12, 14), bit(9, 10)) // VAES VPCLMULQDQ
			// AVX512 4VNNIW 4FMAPS VP2INTERSECT FP16; AMX BF16 TILE INT8
			hide(&e.EDX, bit(2, 3, 8, 22, 23, 24, 25), 0)
		case 1:
			// AVX512-BF16, AMX-FP16
			hide(&e.EAX, bit(5, 21), bit(0, 1, 2, 4, 23)) // SHA512 SM3 SM4 AVX-VNNI AVX-IFMA
			// AMX-COMPLEX, AVX10, APX
			hide(&e.EDX, bit(8, 19, 21), bit(4, 5, 10)) // AVX-VNNI-INT8 NE-CONVERT VNNI-INT16
		}
	case 0x1D, 0x1E, 0x24: // AMX, AVX10
		return false
	case 0x8000_0001:
		hide(&e.ECX, 0, bit(11, 16)) // XOP FMA4
	}
	return true
}

// buildKernel puts the stub into guest memory and makes its page tables the
// kernel half of every address space. The pages are allocated in the same
// order each time, so a checkpoint's RAM has the stub at the same places
// (and writeKernel writes it again, as this bacon has it).
func (m *Machine) buildKernel(nvp uint32) error {
	mem := m.Mem
	t, err := amd64.New(mem, true)
	if err != nil {
		return err
	}
	m.ktabs = t
	page := func(va uint64, prot amd64.Prot) (uint64, error) {
		pa, err := mem.AllocPage()
		if err != nil {
			return 0, err
		}
		return pa, t.Map(va, pa, amd64.ProtKernel|amd64.ProtRead|prot, 0)
	}
	if m.codePA, err = page(stubVA, amd64.ProtExec); err != nil {
		return err
	}
	if m.idtPA, err = page(idtVA, 0); err != nil {
		return err
	}
	if uint64(nvp) > (^uint64(0)-perVPVA)/perVPSize {
		return fmt.Errorf("vm: too many vCPUs (%d)", nvp)
	}
	m.stackPA = make([]uint64, nvp)
	m.vpPA = make([]uint64, nvp)
	for i := uint32(0); i < nvp; i++ {
		if m.vpPA[i], err = page(vpVA(i), amd64.ProtWrite); err != nil {
			return err
		}
		if m.stackPA[i], err = page(vpVA(i)+0x1000, amd64.ProtWrite); err != nil {
			return err
		}
	}
	mem.kernelEntry = t.TableEntry(amd64.KernelIndex)
	return m.writeKernel()
}

// writeKernel writes the stub's code, IDT, TSSs and GDTs.
func (m *Machine) writeKernel() error {
	mem := m.Mem
	code, idt := amd64.StubCode(), amd64.IDT(stubVA)
	lstar, err := fastStub(code, idt)
	if err != nil {
		return err
	}
	m.lstar = lstar
	copy(mem.Page(m.codePA), code)
	copy(mem.Page(m.idtPA), idt)
	for i, pa := range m.vpPA {
		p := mem.Page(pa)
		clear(p)
		tss := amd64.TSS(rsp0VA(uint32(i)))
		fastTSS(tss, rsp0VA(uint32(i)))
		copy(p, tss)
		copy(p[gdtOff:], amd64.GDT(vpVA(uint32(i))))
	}
	return nil
}

// afterLoad writes the stub again over that of a checkpoint's RAM, which an
// older bacon may have made.
func (m *Machine) afterLoad() error {
	if m.se != nil {
		return nil
	}
	return m.writeKernel()
}

// Close destroys the VM. Threads must have released their vCPUs.
func (m *Machine) Close() {
	if m.se != nil {
		m.Mem.Close()
		m.se.close()
		return
	}
	m.Mem.StopRelease()
	for i := range m.vps {
		if c := m.vps[i].c.Load(); c != nil {
			c.Close()
		}
	}
	m.vm.Close()
	m.Mem.Close()
}

func (m *Machine) mapWindow(host uintptr, gpa, size uint64, flags uint32) error {
	s := &m.slots
	s.mu.Lock()
	defer s.mu.Unlock()
	var slot uint32
	if n := len(s.free); n > 0 {
		slot, s.free = s.free[n-1], s.free[:n-1]
	} else {
		slot = s.next
		s.next++
	}
	var f uint32
	if flags&mapWrite == 0 {
		f = kvm.MemReadonly
	}
	if err := m.vm.SetMemory(slot, f, gpa, size, host); err != nil {
		s.free = append(s.free, slot)
		return err
	}
	s.byGPA[gpa] = slot
	return nil
}

func (m *Machine) unmapWindow(gpa, size uint64) error {
	s := &m.slots
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.byGPA[gpa]
	if !ok {
		return fmt.Errorf("vm: no window at %#x", gpa)
	}
	if err := m.vm.SetMemory(slot, 0, gpa, 0, 0); err != nil {
		return err
	}
	delete(s.byGPA, gpa)
	s.free = append(s.free, slot)
	return nil
}

// bindVP makes VP idx usable by v's thread, creating its vCPU on first
// use. The thread stays locked to the goroutine until unbindVP, so that
// cancelVP can signal it.
func (m *Machine) bindVP(v *VCPU, idx uint32) error {
	if m.se != nil {
		return m.seBind(v, idx)
	}
	vp := &m.vps[idx]
	c := vp.c.Load()
	if c == nil {
		m.vpMu.Lock()
		if c = vp.c.Load(); c == nil {
			var err error
			if c, err = m.vm.NewVCPU(idx); err == nil {
				if err = c.SetCPUID(m.cpuid); err != nil {
					c.Close()
				} else if m.tscOff && c.SetTSCOffset(0) != nil {
					m.tscBroken.Store(true)
				}
			}
			if err != nil {
				m.vpMu.Unlock()
				return err
			}
			vp.c.Store(c)
		}
		m.vpMu.Unlock()
	}
	runtime.LockOSThread()
	v.c = c
	vp.tid.Store(int32(unix.Gettid()))
	return nil
}

// unbindVP is called on v's thread before its VP goes back to the pool.
func (m *Machine) unbindVP(v *VCPU) {
	if m.se != nil {
		m.seUnbind(v)
		return
	}
	m.vps[v.Index].tid.Store(0)
	v.c = nil
	runtime.UnlockOSThread()
}

var pid = os.Getpid()

// cancelVP makes VP i leave the guest. A cancel of a VP that is not running
// makes its next Run return at once, which every thread tolerates.
func (m *Machine) cancelVP(i uint32) error {
	if m.se != nil {
		m.se.cancel(i)
		return nil
	}
	vp := &m.vps[i]
	c := vp.c.Load()
	if c == nil {
		return nil
	}
	c.RequestExit()
	if tid := vp.tid.Load(); tid != 0 {
		unix.Tgkill(pid, int(tid), unix.SIGURG)
	}
	return nil
}

func kernelCode() kvm.Segment {
	return kvm.Segment{Limit: 0xFFFFFFFF, Selector: amd64.KernelCS, Type: 0xB, Present: 1, S: 1, L: 1, G: 1}
}

func kernelData() kvm.Segment {
	return kvm.Segment{Limit: 0xFFFFFFFF, Selector: amd64.KernelDS, Type: 0x3, Present: 1, S: 1, DB: 1, G: 1}
}

func userData(base uint64) kvm.Segment {
	return kvm.Segment{Base: base, Limit: 0xFFFFFFFF, Selector: amd64.UserDS, Type: 0x3, Present: 1, DPL: 3, S: 1, DB: 1, G: 1}
}

// initMode puts a newly bound VP into the stub with no user context yet.
func (v *VCPU) initMode() error {
	if v.stub != nil {
		return v.seInitMode()
	}
	m := v.m
	v.stack = m.Mem.Page(m.stackPA[v.Index])
	clear(v.stack[rsp0Off:])
	v.fast = m.Mem.Page(m.vpPA[v.Index])[fastOff : fastOff+fastSize]
	clear(v.fast)
	var s kvm.Sregs
	if err := v.c.GetSregs(&s); err != nil {
		return err
	}
	s.CS, s.SS = kernelCode(), kernelData()
	s.DS, s.ES, s.FS, s.GS = userData(0), userData(0), userData(0), userData(0)
	s.TR = kvm.Segment{Base: vpVA(v.Index), Limit: amd64.TSSLimit, Selector: amd64.TSSSel, Type: 0xB, Present: 1}
	s.LDT = kvm.Segment{Unusable: 1}
	s.GDT = kvm.DTable{Base: vpVA(v.Index) + gdtOff, Limit: amd64.GDTLimit}
	s.IDT = kvm.DTable{Base: idtVA, Limit: amd64.IDTLimit}
	s.CR0, s.CR3, s.CR4, s.EFER = amd64.CR0, m.ktabs.Root, amd64.CR4, amd64.EFERSyscall
	if m.avx {
		s.CR4 |= amd64.CR4OSXSAVE
		if v.xsave == nil {
			v.xsave = new(kvm.Xsave)
		}
		if err := v.c.SetXCR0(xcr0AVX); err != nil {
			return fmt.Errorf("kvm: XCR0: %w", err)
		}
	}
	if err := v.c.SetSregs(&s); err != nil {
		return fmt.Errorf("kvm: special registers: %w", err)
	}
	if err := v.c.SetMSRs(map[uint32]uint64{
		amd64.MSRStar:   amd64.Star,
		amd64.MSRLstar:  m.lstar,
		amd64.MSRCstar:  stubVA + amd64.StubEntry(amd64.SyscallPort),
		amd64.MSRSfmask: amd64.SfmaskAll,
		msrKernelGSBase: fastVA(v.Index),
		msrPAT:          amd64.PAT, // with WC, for the GPU's memory (pt.MemWC)
	}); err != nil {
		return err
	}
	*v.c.Regs() = kvm.Regs{RIP: stubVA + amd64.StubReturn, RSP: rsp0VA(v.Index) - amd64.FrameErr, RFLAGS: 2}
	v.c.MarkRegs()
	v.setFrame(amd64.FrameCS, amd64.UserCS)
	v.setFrame(amd64.FrameSS, amd64.UserDS)
	v.root, v.inUser, v.canceled = m.ktabs.Root, false, false
	if v.wantRoot == 0 {
		v.wantRoot = m.ktabs.Root // until SetRoot
	}
	return nil
}

func (v *VCPU) frame(slot int) uint64 {
	return binary.LittleEndian.Uint64(v.stack[rsp0Off-slot:])
}

func (v *VCPU) setFrame(slot int, val uint64) {
	binary.LittleEndian.PutUint64(v.stack[rsp0Off-slot:], val)
}

func (v *VCPU) scratch(slot int) uint64 {
	return binary.LittleEndian.Uint64(v.stack[rsp0Off+slot:])
}

func (v *VCPU) setScratch(slot int, val uint64) {
	binary.LittleEndian.PutUint64(v.stack[rsp0Off+slot:], val)
}

// SetRoot switches the address space (CR3) at the next Run.
func (v *VCPU) SetRoot(cr3 uint64) error {
	v.wantRoot = cr3
	return nil
}

// user returns the user's RIP, RSP and RFLAGS.
func (v *VCPU) user() (rip, rsp, rflags uint64) {
	if v.inUser {
		g := v.c.Regs()
		return g.RIP, g.RSP, g.RFLAGS
	}
	return v.frame(amd64.FrameRIP), v.frame(amd64.FrameRSP), v.frame(amd64.FrameRFLAGS)
}

func (v *VCPU) setUser(rip, rsp, rflags uint64) {
	rflags = rflags&userFlags | rflagsDefault
	if v.inUser {
		g := v.c.Regs()
		g.RIP, g.RSP, g.RFLAGS = rip, rsp, rflags
		v.c.MarkRegs()
		return
	}
	v.setFrame(amd64.FrameRIP, rip)
	v.setFrame(amd64.FrameRSP, rsp)
	v.setFrame(amd64.FrameRFLAGS, rflags)
	v.setFrame(amd64.FrameCS, amd64.UserCS)
	v.setFrame(amd64.FrameSS, amd64.UserDS)
}

func (v *VCPU) setPC(rip uint64) {
	_, rsp, rflags := v.user()
	v.setUser(rip, rsp, rflags)
}

// gprs maps Regs.GPR to the fields of the run structure.
func gprs(g *kvm.Regs) [16]*uint64 {
	return [16]*uint64{&g.RAX, &g.RCX, &g.RDX, &g.RBX, &g.RSP, &g.RBP, &g.RSI, &g.RDI,
		&g.R8, &g.R9, &g.R10, &g.R11, &g.R12, &g.R13, &g.R14, &g.R15}
}

// GetRegs reads the full user context.
func (v *VCPU) GetRegs(r *Regs) error {
	if v.stub != nil {
		return v.seGetRegs(r)
	}
	for i, p := range gprs(v.c.Regs()) {
		r.GPR[i] = *p
	}
	r.RIP, r.GPR[RSP], r.RFLAGS = v.user()
	var s kvm.Sregs
	if err := v.c.GetSregs(&s); err != nil {
		return err
	}
	r.FSBase, r.GSBase = s.FS.Base, s.GS.Base
	if v.m.avx {
		if err := v.c.GetXsave(v.xsave); err != nil {
			return err
		}
		r.GetXsave(v.xsave[:])
		return nil
	}
	r.YMMH = [16][2]uint64{}
	var f kvm.FPU
	if err := v.c.GetFPU(&f); err != nil {
		return err
	}
	r.FpCS[0] = uint64(f.FCW) | uint64(f.FSW)<<16 | uint64(f.FTWX)<<32 | uint64(f.LastOpcode)<<48
	r.FpCS[1] = f.LastIP
	r.XmmCS[0] = f.LastDP
	r.XmmCS[1] = uint64(f.MXCSR) | 0xFFFF<<32
	for i := range r.XMM {
		r.XMM[i] = [2]uint64{binary.LittleEndian.Uint64(f.XMM[i][:]), binary.LittleEndian.Uint64(f.XMM[i][8:])}
	}
	for i := range r.ST {
		r.ST[i] = [2]uint64{binary.LittleEndian.Uint64(f.FPR[i][:]), binary.LittleEndian.Uint64(f.FPR[i][8:])}
	}
	return nil
}

// SetRegs loads a full user context; the next Run continues at r.RIP.
func (v *VCPU) SetRegs(r *Regs) error {
	if v.stub != nil {
		return v.seSetRegs(r)
	}
	g := v.c.Regs()
	for i, p := range gprs(g) {
		if i != RSP {
			*p = r.GPR[i]
		}
	}
	v.c.MarkRegs()
	v.setUser(r.RIP, r.GPR[RSP], r.RFLAGS)
	if err := v.setBases(&r.FSBase, &r.GSBase); err != nil {
		return err
	}
	if v.m.avx {
		r.PutXsave(v.xsave[:])
		return v.c.SetXsave(v.xsave)
	}
	f := kvm.FPU{
		FCW: uint16(r.FpCS[0]), FSW: uint16(r.FpCS[0] >> 16), FTWX: uint8(r.FpCS[0] >> 32), LastOpcode: uint16(r.FpCS[0] >> 48),
		LastIP: r.FpCS[1], LastDP: r.XmmCS[0], MXCSR: uint32(r.XmmCS[1]),
	}
	for i, x := range r.XMM {
		binary.LittleEndian.PutUint64(f.XMM[i][:], x[0])
		binary.LittleEndian.PutUint64(f.XMM[i][8:], x[1])
	}
	for i, x := range r.ST {
		binary.LittleEndian.PutUint64(f.FPR[i][:], x[0])
		binary.LittleEndian.PutUint64(f.FPR[i][8:], x[1])
	}
	return v.c.SetFPU(&f)
}

// setBases changes the FS and GS bases that are not nil.
func (v *VCPU) setBases(fs, gs *uint64) error {
	if s := v.stub; s != nil {
		if fs != nil {
			s.regs.Fs_base = *fs
		}
		if gs != nil {
			s.regs.Gs_base = *gs
		}
		s.dirty = true
		return nil
	}
	var s kvm.Sregs
	if err := v.c.GetSregs(&s); err != nil {
		return err
	}
	if fs != nil {
		s.FS = userData(*fs)
	}
	if gs != nil {
		s.GS = userData(*gs)
	}
	return v.c.SetSregs(&s)
}

// UserSP returns the stack pointer.
func (v *VCPU) UserSP() (uint64, error) {
	if v.stub != nil {
		return v.stub.regs.Rsp, nil
	}
	_, rsp, _ := v.user()
	return rsp, nil
}

// FSBase / SetFSBase / GSBase / SetGSBase implement arch_prctl.
func (v *VCPU) FSBase() (uint64, error) {
	if v.stub != nil {
		return v.stub.regs.Fs_base, nil
	}
	var s kvm.Sregs
	err := v.c.GetSregs(&s)
	return s.FS.Base, err
}

func (v *VCPU) GSBase() (uint64, error) {
	if v.stub != nil {
		return v.stub.regs.Gs_base, nil
	}
	var s kvm.Sregs
	err := v.c.GetSregs(&s)
	return s.GS.Base, err
}

func (v *VCPU) SetFSBase(b uint64) error { return v.setBases(&b, nil) }
func (v *VCPU) SetGSBase(b uint64) error { return v.setBases(nil, &b) }

// enterStub moves a VP stopped in user mode into the stub, as if it had
// trapped, so that the return path can load CR3. If cr3 is not 0, it also
// loads that.
func (v *VCPU) enterStub(cr3 uint64) error {
	var s kvm.Sregs
	if err := v.c.GetSregs(&s); err != nil {
		return err
	}
	if v.inUser {
		s.CS, s.SS = kernelCode(), kernelData()
	}
	if cr3 != 0 {
		s.CR3 = cr3
	}
	if err := v.c.SetSregs(&s); err != nil {
		return err
	}
	if v.inUser {
		g := v.c.Regs()
		rip, rsp, rflags := g.RIP, g.RSP, g.RFLAGS
		g.RIP, g.RSP, g.RFLAGS = stubVA+amd64.StubReturn, rsp0VA(v.Index)-amd64.FrameErr, 2
		v.c.MarkRegs()
		v.inUser = false
		v.setUser(rip, rsp, rflags)
	}
	return nil
}

// Run enters the guest. flush requests a TLB invalidation first (done by
// reloading CR3). It returns the next trap.
func (v *VCPU) Run(flush bool, t *Trap) error {
	if v.stub != nil {
		return v.seRunTrap(flush, t)
	}
	if v.canceled {
		v.canceled = false
		return ErrCanceled
	}
	load := flush || v.root != v.wantRoot
	// The stub runs on the tables in CR3 until it loads the new ones. Those
	// of another address space may be freed already (after an exec), so
	// switch to the new ones first; only the stub's own are always there.
	var cr3 uint64
	if v.root != v.wantRoot && v.root != v.m.ktabs.Root {
		cr3 = v.wantRoot
	}
	if v.inUser && load || cr3 != 0 {
		if err := v.enterStub(cr3); err != nil {
			return err
		}
	}
	if load {
		// Also after loading it above: that need not flush the TLB.
		v.setScratch(amd64.ScratchRoot, v.wantRoot)
		v.setScratch(amd64.ScratchFlags, amd64.ScratchLoadRoot)
		v.root = v.wantRoot
	}
	for {
		reason, err := v.c.Run()
		if errors.Is(err, unix.EINTR) {
			canceled := v.c.ClearExit()
			if in, _ := inFast(v.c.Regs().RIP); in {
				// In the fast path, which ends in user mode or in the
				// stub's entry: let it, and leave as soon as it has.
				v.canceled = v.canceled || canceled
				v.c.RequestWindow()
				continue
			}
			if v.stopped() {
				// An exception is on its way out: report it first.
				v.canceled = v.canceled || canceled
				continue
			}
			if !canceled {
				continue // a signal for the thread
			}
			return ErrCanceled
		}
		if err != nil {
			return fmt.Errorf("vcpu %d: run: %w (%s)", v.Index, err, v.DebugState())
		}
		v.c.ClearWindow()
		switch reason {
		case kvm.ExitIRQWindowOpen:
			// Out of the fast path, in user mode.
			v.inUser = true
			if v.canceled {
				v.canceled = false
				return ErrCanceled
			}
			continue
		case kvm.ExitIO:
			return v.trap(t)
		case kvm.ExitShutdown:
			return fmt.Errorf("vcpu %d: triple fault (%s)", v.Index, v.DebugState())
		case kvm.ExitMMIO:
			gpa := binary.LittleEndian.Uint64(v.c.ExitData(8))
			return fmt.Errorf("vcpu %d: access to unmapped GPA %#x (%s)", v.Index, gpa, v.DebugState())
		case kvm.ExitFailEntry:
			return fmt.Errorf("vcpu %d: entry failed, reason %#x (%s)", v.Index, binary.LittleEndian.Uint64(v.c.ExitData(8)), v.DebugState())
		case kvm.ExitInternalError:
			return fmt.Errorf("vcpu %d: KVM internal error %d (%s)", v.Index, binary.LittleEndian.Uint32(v.c.ExitData(4)), v.DebugState())
		default:
			return fmt.Errorf("vcpu %d: unexpected exit %d (%s)", v.Index, reason, v.DebugState())
		}
	}
}

// stopped brings a VP that a signal stopped into one of the two states. It
// reports true if the VP was entering the stub for an exception, which must
// run on to its exit.
func (v *VCPU) stopped() bool {
	g := v.c.Regs()
	if g.RIP < stubVA || g.RIP >= stubVA+amd64.PageSize {
		v.inUser = true
		return false
	}
	p := amd64.StubAt(g.RIP - stubVA)
	if p.Entering {
		return true
	}
	// On the way back: start the return path again.
	if p.RAXSaved {
		g.RAX = v.scratch(amd64.ScratchRAX)
	}
	g.RIP, g.RSP = stubVA+amd64.StubReturn, rsp0VA(v.Index)-amd64.FrameErr
	v.c.MarkRegs()
	v.inUser = false
	return false
}

// trap decodes the exception or system call that the stub reported with OUT.
func (v *VCPU) trap(t *Trap) error {
	port, out, size, _ := v.c.IO()
	g := v.c.Regs()
	if !out || size != 1 || port > amd64.SyscallPort || g.RIP < stubVA+amd64.StubEntry(int(port)) || g.RIP >= stubVA+amd64.StubEntry(int(port)+1) {
		return fmt.Errorf("vcpu %d: unexpected I/O to port %#x (%s)", v.Index, port, v.DebugState())
	}
	if port == 14 && v.frame(amd64.FrameCS)&3 == 0 {
		// A page fault in ring 0: only the fast path's user accesses may
		// fault. The system call goes the slow way.
		if _, user := inFast(v.frame(amd64.FrameRIP)); !user {
			return fmt.Errorf("vcpu %d: page fault in the stub at %#x (%s)", v.Index, v.frame(amd64.FrameRIP), v.DebugState())
		}
		if err := v.fastFixup(); err != nil {
			return err
		}
		port = amd64.SyscallPort
	}
	// Continue at the return path; KVM would otherwise step over the OUT.
	g.RIP = stubVA + amd64.StubReturn
	v.inUser = false
	if port == amd64.SyscallPort {
		// SYSCALL left the user's state in registers; put it into the frame
		// as if the instruction had faulted, like the #UD of WHP.
		rip, rsp, rflags := g.RCX-2, g.RSP, g.R11
		g.RSP = rsp0VA(v.Index) - amd64.FrameErr
		v.c.MarkRegs()
		v.setUser(rip, rsp, rflags)
		v.setFrame(amd64.FrameErr, 0)
		*t = Trap{
			Kind: TrapSyscall, Nr: g.RAX, Args: [6]uint64{g.RDI, g.RSI, g.RDX, g.R10, g.R8, g.R9}, PC: rip,
			arch: archTrap{rip: rip, rflags: rflags, vector: excInvalidOpcode, resumeRIP: rip},
		}
		return nil
	}
	v.c.MarkRegs()
	a := archTrap{
		rip:     v.frame(amd64.FrameRIP),
		rflags:  v.frame(amd64.FrameRFLAGS),
		vector:  uint8(port),
		errcode: uint32(v.frame(amd64.FrameErr)),
	}
	if a.vector == excBreakpoint {
		a.rip-- // INT3 traps after the instruction; report the instruction
	}
	a.resumeRIP = a.rip
	*t = Trap{arch: a, PC: a.rip}
	return v.decode(t, exception{
		cr2: v.scratch(amd64.ScratchCR2),
		sysArgs: func() ([7]uint64, error) {
			return [7]uint64{g.RAX, g.RDI, g.RSI, g.RDX, g.R10, g.R8, g.R9}, nil
		},
	})
}

// ReturnSyscall completes a SYSCALL with result ret, emulating its effects
// on RCX and R11.
func (v *VCPU) ReturnSyscall(t *Trap, ret uint64) error {
	if v.stub != nil {
		v.seReturnSyscall(t, ret)
		return nil
	}
	next := t.arch.rip + 2
	v.setPC(next)
	g := v.c.Regs()
	g.RAX, g.RCX, g.R11 = ret, next, t.arch.rflags
	v.c.MarkRegs()
	return nil
}

// Resume continues after a fixed fault (re-executing the instruction).
func (v *VCPU) Resume(t *Trap) error {
	if s := v.stub; s != nil {
		s.regs.Rip, s.dirty = t.arch.resumeRIP, true
		return nil
	}
	v.setPC(t.arch.resumeRIP)
	return nil
}

// RestartSyscall makes the next Run execute the SYSCALL again.
func (v *VCPU) RestartSyscall(t *Trap) error {
	if s := v.stub; s != nil {
		s.regs.Rip, s.regs.Rax, s.dirty = t.arch.rip, t.Nr, true
		return nil
	}
	v.setPC(t.arch.rip)
	v.c.Regs().RAX = t.Nr
	v.c.MarkRegs()
	return nil
}

// SetSyscallRet overrides the result register.
func (v *VCPU) SetSyscallRet(ret uint64) error {
	if s := v.stub; s != nil {
		s.regs.Rax, s.dirty = ret, true
		return nil
	}
	v.c.Regs().RAX = ret
	v.c.MarkRegs()
	return nil
}

// DebugState describes where the vCPU is (for diagnostics).
func (v *VCPU) DebugState() string {
	if v.stub != nil {
		return v.seDebugState()
	}
	g := v.c.Regs()
	rip, rsp, rflags := v.user()
	var s kvm.Sregs
	v.c.GetSregs(&s)
	return fmt.Sprintf("rip=%#x rsp=%#x rflags=%#x cr3=%#x user=%v vcpu-rip=%#x vcpu-rsp=%#x", rip, rsp, rflags, s.CR3, v.inUser, g.RIP, g.RSP)
}

// WillUseKVM reports whether NewMachine would run guest code with KVM
// rather than in stub processes (which a confined process must be allowed
// to start: package lockdown).
func WillUseKVM() bool {
	switch os.Getenv("BACON_BACKEND") {
	case "kvm":
		return true
	case "systrap", "ptrace":
		return false
	}
	return kvm.Open() == nil
}
