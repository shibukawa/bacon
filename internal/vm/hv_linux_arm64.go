package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/kvm"
)

// Linux on arm64 runs guest code with KVM if it can (the KVM part of an
// arm64 machine, see vm_arm64.go), otherwise in traced stub processes
// (ptrace backend, stub_linux_arm64.go), or interprets it
// (BACON_BACKEND=interp).
//
// KVM runs the EL1 stub of the other hypervisors, but an hvc of the guest
// does not reach the host: KVM answers it as a PSCI or SMCCC call. The SMCCC
// filter of Linux 6.4 could forward it, but only for function numbers in
// W0 outside the architecture's range, so the stub would have to give up
// X0 anyway. Instead the stub leaves the guest with a store to a page that
// is mapped at a guest physical address without memory (kvmExitGPA), which
// every KVM reports as KVM_EXIT_MMIO (arm64.MMIOVectors). The offset in
// the page says which vector it is. KVM steps over the store when the vCPU
// runs again, which the host makes it do at once with immediate_exit, so
// that a stopped vCPU always has a consistent state: after the store, at
// the stub's post-exit path, with the user's X1 in the scratch page
// (atExit).
//
// KVM has no synchronized registers on arm64: each register is one
// KVM_GET_ONE_REG or KVM_SET_ONE_REG. The stub puts what a trap needs into
// the scratch page (ESR, ELR, SPSR, FAR, X0 to X8), and the host continues
// with the post-exit path (resumeStub), so that a system call takes no
// register access. Cancel is that of x86-64: immediate_exit and SIGURG.

const hasFastCalls = true // KVM runs the fast path; the stub backends run no EL1 code

// The exit page: its guest physical address has no memory slot.
const (
	kvmExitGPA = RAMBase - 0x1000
	kvmExitVA  = KernelVA + 0x2000 // after the EL1 stack page
)

type machState struct {
	ip *ipMachine // the interpreter's part (interp_arm64.go)
	st *lxMachine // and the ptrace backend's, unless it only interprets

	vm    *kvm.VM // KVM
	vps   []kvmVP
	slots slotTable
}

type kvmVP struct {
	c      *kvm.VCPU
	tid    atomic.Int32 // thread that has the VP bound, 0 if none
	cancel atomic.Bool  // cancelVP since the last canceled run
}

type vpState struct {
	ip *ipVP

	c         *kvm.VCPU
	atExit    bool // stopped at the stub's exit, the user's X1 in the scratch page
	flushNext bool // the next run starts with the flush routine (leavePost)
}

var kvmRegs = [numRegs]kvm.Reg{
	rSP0: kvm.SP, rSP1: kvm.SpEl1, rPC: kvm.PC, rPSTATE: kvm.PSTATE,
	rELR1: kvm.ElrEl1, rSPSR1: kvm.SpsrEl1, rESR1: kvm.EsrEl1, rFAR1: kvm.FarEl1,
	rTPIDR0: kvm.TpidrEl0, rTPIDR1: kvm.TpidrEl1, rFPCR: kvm.FPCR, rFPSR: kvm.FPSR,
	rSCTLR1: kvm.SctlrEl1, rTCR1: kvm.TcrEl1, rMAIR1: kvm.MairEl1, rCPACR1: kvm.CpacrEl1,
	rTTBR0: kvm.Ttbr0El1, rTTBR1: kvm.Ttbr1El1, rVBAR1: kvm.VbarEl1, rCNTKCTL1: kvm.CntkctlEl1,
}

func init() {
	for i := 0; i < 31; i++ {
		kvmRegs[rX(i)] = kvm.X(i)
	}
}

// NewMachine makes a machine with the backend that BACON_BACKEND names:
// kvm, ptrace or interp. Without it, KVM if /dev/kvm can be opened, ptrace
// otherwise.
func NewMachine(cfg Config) (*Machine, error) {
	switch b := os.Getenv("BACON_BACKEND"); b {
	case "kvm":
		return newKVMMachine(cfg)
	case "ptrace":
		return newLxMachine(cfg)
	case "interp":
		return newInterpMachine(cfg)
	case "":
		kerr := kvm.Open()
		if kerr == nil {
			return newKVMMachine(cfg)
		}
		m, err := newLxMachine(cfg)
		if err != nil {
			err = fmt.Errorf("%w; without KVM: %w (BACON_BACKEND=interp interprets guest code instead, slowly)", kerr, err)
		}
		return m, err
	default:
		return nil, fmt.Errorf("BACON_BACKEND=%s: not kvm, ptrace or interp", b)
	}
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
	// Memory slots are in host pages; the guest's pages are 4 KB anyway.
	hostPage := uint64(os.Getpagesize())
	cfg.RAM = (cfg.RAM + hostPage - 1) &^ (hostPage - 1)
	// Stage 1 with 4 KB pages reaches 48 bits without LPA2 (TCR_EL1.DS).
	ipa := min(kvm.IPABits(), 48)
	if RAMBase+cfg.RAM > 1<<uint(ipa) {
		return nil, fmt.Errorf("RAM %d exceeds %d-bit IPA", cfg.RAM, ipa)
	}
	v, err := kvm.NewVM(ipa)
	if err != nil {
		return nil, err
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
		machState: machState{vm: v, vps: make([]kvmVP, cfg.VCPU)},
		Mem:       mem, tcr: arm64.TCR(arm64.IPSForBits(ipa)),
	}
	m.slots = slotTable{next: slotFirst, byGPA: map[uint64]uint32{}}
	top := uint64(1) << uint(ipa)
	if cfg.Shared != nil {
		// The cache as a whole is one read-only slot, as on x86-64.
		mem.attachShared(cfg.Shared, top, func(uintptr, uint64, uint64, uint32) error { return nil })
		if s := mem.shared; s != nil {
			if err := v.SetMemory(slotShared, kvm.MemReadonly, s.base, s.size, s.host); err != nil {
				m.Close()
				return nil, err
			}
		}
	}
	mem.setWindowHooks(m.mapWindow, m.unmapWindow, top)
	// All vCPUs now: creating one sets the VM's counter offset (unless
	// KVM_ARM_SET_COUNTER_OFFSET of Linux 6.4 fixed it), so the guest's
	// counter would go back by the time since the VM was created.
	for i := range m.vps {
		c, err := v.NewVCPU(uint32(i))
		if err != nil {
			m.Close()
			return nil, err
		}
		m.vps[i].c = c
	}
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	if err := m.afterLoad(); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

// afterLoad makes the vector pages exit with MMIO (arm64.MMIOVectors) and
// maps the exit page, also in a checkpoint's RAM, which another backend may
// have made. The page goes into the table of the stub's code page: this
// allocates no page, so RAM is laid out as with the other backends.
func (m *Machine) afterLoad() error {
	if m.vm == nil {
		return nil
	}
	vectors := arm64.VCPUVectors()
	if err := arm64.AddFast(vectors); err != nil {
		return err
	}
	if err := arm64.MMIOVectors(vectors, kvmExitVA); err != nil {
		return err
	}
	for _, pa := range m.vecPA {
		copy(m.Mem.Page(pa), vectors)
	}
	return m.ktabs.Map(kvmExitVA, kvmExitGPA, arm64.ProtKernel|arm64.ProtRead|arm64.ProtWrite, 0)
}

// Backend names what runs the guest's code: "kvm", "ptrace" or "interp".
func (m *Machine) Backend() string {
	switch {
	case m.vm != nil:
		return "kvm"
	case m.st != nil:
		return "ptrace"
	}
	return "interp"
}

func (m *Machine) Close() {
	m.Mem.StopRelease()
	if m.vm != nil {
		for i := range m.vps {
			if c := m.vps[i].c; c != nil {
				c.Close()
			}
		}
		m.vm.Close()
	}
	if m.st != nil {
		m.st.close()
	}
	m.Mem.Close()
	if m.st != nil {
		m.st.ram.Close()
	}
}

// bindVP makes VP idx usable by v's thread. With KVM, the thread stays
// locked to the goroutine until unbindVP, so that cancelVP can signal it.
// Otherwise v gets the thread's stub.
func (m *Machine) bindVP(v *VCPU, idx uint32) error {
	if m.vm != nil {
		vp := &m.vps[idx]
		runtime.LockOSThread()
		v.c, v.atExit = vp.c, false
		vp.tid.Store(int32(unix.Gettid()))
		return nil
	}
	m.ipBind(v, idx)
	if m.st != nil {
		s, err := m.st.bind(idx)
		if err != nil {
			m.ipUnbind(v)
			return err
		}
		v.ip.native = s
		// The stub's thread may hold another guest thread's vector
		// registers: the first run writes this one's.
		v.ip.vDirty = true
	}
	return nil
}

// unbindVP is called before v's VP goes back to the pool.
func (m *Machine) unbindVP(v *VCPU) {
	if m.vm != nil {
		m.vps[v.Index].tid.Store(0)
		v.c, v.atExit = nil, false
		runtime.UnlockOSThread()
		return
	}
	idx := v.Index
	m.ipUnbind(v)
	if m.st != nil {
		m.st.unbind(idx)
	}
}

var pid = os.Getpid()

// cancelVP makes VP i leave the guest. A cancel of a VP that is not running
// makes its next run return at once, which every thread tolerates.
func (m *Machine) cancelVP(i uint32) error {
	if m.vm != nil {
		vp := &m.vps[i]
		vp.cancel.Store(true)
		vp.c.RequestExit()
		if tid := vp.tid.Load(); tid != 0 {
			unix.Tgkill(pid, int(tid), unix.SIGURG)
		}
		return nil
	}
	m.ipCancel(i)
	if m.st != nil {
		m.st.cancel(i)
	}
	return nil
}

func (v *VCPU) hvInit() error { return nil }

// userX1 is where the user's X1 is while the vCPU is at the stub's exit.
func (v *VCPU) userX1() []byte { return v.scratch[arm64.ScratchX+8:] }

func (v *VCPU) getRegs(names []reg, vals []uint64) error {
	if v.ip != nil {
		v.ip.getRegs(names, vals)
		return nil
	}
	for i, r := range names {
		if r == rX(1) && v.atExit {
			vals[i] = binary.LittleEndian.Uint64(v.userX1())
			continue
		}
		val, err := v.c.GetReg(kvmRegs[r])
		if err != nil {
			return err
		}
		vals[i] = val
	}
	return nil
}

func (v *VCPU) setRegs(names []reg, vals []uint64) error {
	if v.ip != nil {
		v.ip.setRegs(names, vals)
		return nil
	}
	le := binary.LittleEndian
	stub := v.atExit
	if stub {
		// The post-exit path loads X1; a new PC skips that, so X1 must be
		// the user's then.
		for i, r := range names {
			switch r {
			case rX(1):
				le.PutUint64(v.userX1(), vals[i])
			case rPC:
				v.atExit = false
			}
		}
		if !v.atExit {
			if err := v.c.SetReg(kvmRegs[rX(1)], le.Uint64(v.userX1())); err != nil {
				return err
			}
		}
	}
	for i, r := range names {
		if r == rX(1) && stub {
			continue
		}
		if err := v.c.SetReg(kvmRegs[r], vals[i]); err != nil {
			return err
		}
	}
	return nil
}

func (v *VCPU) getQ(q *[32][2]uint64) error {
	if v.ip != nil {
		v.ip.getQ(q)
		return nil
	}
	for i := range q {
		val, err := v.c.GetReg128(kvm.V(i))
		if err != nil {
			return err
		}
		q[i] = val
	}
	return nil
}

func (v *VCPU) setQ(q *[32][2]uint64) error {
	if v.ip != nil {
		v.ip.setQ(q)
		return nil
	}
	for i := range q {
		if err := v.c.SetReg128(kvm.V(i), q[i]); err != nil {
			return err
		}
	}
	return nil
}

// HostCounter returns the host's virtual counter.
func HostCounter() uint64 { return arm64.HostCounter() }

// GuestCounter returns the counter the guest reads: with KVM the VM's
// virtual counter, now (KVM keeps it at an offset from the host's);
// otherwise the host's, as guest code runs on the host.
func (v *VCPU) GuestCounter() (uint64, error) {
	if v.ip != nil {
		return HostCounter(), nil
	}
	return v.c.GetReg(kvm.CntvctEl0)
}

// hvPastHvc makes the stubbed vCPU continue after its exit. With KVM it is
// there already (hvRun completed the store).
func (v *VCPU) hvPastHvc() {
	if v.ip != nil {
		v.ip.pastHvc(v.scratch)
	}
}

func (v *VCPU) hvRun(e *vpExit) error {
	if v.ip != nil {
		return v.ip.run(v, e)
	}
	vp := &v.m.vps[v.Index]
	// From the exit, the post-exit path loads X1 again.
	v.atExit = false
	if v.flushNext {
		// The flush routine returns to ELR and SPSR, the user's.
		if err := v.c.SetReg(kvm.PC, FlushVA); err != nil {
			return err
		}
		if err := v.c.SetReg(kvm.PSTATE, 0x3C5); err != nil {
			return err
		}
		v.flushNext = false
	}
	if vp.cancel.Load() {
		v.c.RequestExit() // one that came while the vCPU was out
	}
	for {
		reason, err := v.c.Run()
		if errors.Is(err, unix.EINTR) {
			if !v.c.ClearExit() && !vp.cancel.Load() {
				continue // a signal for the thread
			}
			vp.cancel.Store(false)
			if err := v.leavePost(); err != nil {
				return err
			}
			e.kind = exitCanceled
			return nil
		}
		if err != nil {
			return fmt.Errorf("vcpu %d: run: %w (%s)", v.Index, err, v.DebugState())
		}
		e.kind = exitOther
		switch reason {
		case kvm.ExitMMIO:
			gpa, write, size := v.c.MMIO()
			off := gpa - kvmExitGPA
			if !write || size != 8 || gpa < kvmExitGPA || off >= 8*arm64.VectorEntries || off%8 != 0 {
				e.desc = fmt.Sprintf("access to unmapped GPA %#x (write=%v size=%d; %s)", gpa, write, size, v.DebugState())
				return nil
			}
			if err := v.complete(); err != nil {
				return err
			}
			e.kind, e.imm = exitHvc, uint16(off/8)
			if e.imm == arm64.VecLowerA64Sync {
				le := binary.LittleEndian
				for i := range e.x {
					e.x[i] = le.Uint64(v.scratch[arm64.ScratchX+8*i:])
				}
				v.atExit = true
			}
		case kvm.ExitFailEntry:
			e.desc = fmt.Sprintf("entry failed, reason %#x (%s)", binary.LittleEndian.Uint64(v.c.ExitData(8)), v.DebugState())
		case kvm.ExitInternalError:
			e.desc = fmt.Sprintf("KVM internal error %d (%s)", binary.LittleEndian.Uint32(v.c.ExitData(4)), v.DebugState())
		default:
			e.desc = fmt.Sprintf("unexpected exit %d (%s)", reason, v.DebugState())
		}
		return nil
	}
}

// leavePost moves a vCPU that a cancel stopped on its way back to the user
// (the stub's post-exit path or the flush routine) there, doing on the host
// what is left of the way. A cancel usually stops it right after an exit,
// before it ran an instruction: the vCPU of a thread that is out for a
// system call. Run would let it go on in the guest (as from the stub's
// entry, which ends with an exit soon), and the user's code would run on
// past the cancel.
func (v *VCPU) leavePost() error {
	pc, err := v.c.GetReg(kvm.PC)
	if err != nil {
		return err
	}
	base := perVCPUVA(v.Index)
	in, pushed := arm64.MMIOPost(pc - base)
	flush := pc >= FlushVA && pc < FlushVA+6*4
	if !in && !flush {
		return nil
	}
	le := binary.LittleEndian
	set := func(r kvm.Reg, val uint64) {
		if err == nil {
			err = v.c.SetReg(r, val)
		}
	}
	if in {
		if pushed {
			sp, err := v.c.GetReg(kvm.SpEl1)
			if err != nil {
				return err
			}
			at := sp - (base + scratchOff)
			if at+16 > uint64(len(v.scratch)) {
				return fmt.Errorf("vcpu %d: EL1 stack at %#x in the post-exit path", v.Index, sp)
			}
			set(kvm.X(0), le.Uint64(v.scratch[at:]))
			set(kvm.X(2), le.Uint64(v.scratch[at+8:]))
			set(kvm.SpEl1, sp+16)
		}
		// The path from its start.
		flags := le.Uint64(v.scratch[arm64.ScratchFlags:])
		if flags&arm64.ResumeRoot != 0 {
			set(kvm.Ttbr0El1, le.Uint64(v.scratch[arm64.ScratchRoot:]))
		}
		if flags&arm64.ResumeRet != 0 {
			set(kvm.X(0), le.Uint64(v.scratch[arm64.ScratchRet:]))
		}
		set(kvm.X(1), le.Uint64(v.userX1()))
		flush = flags&arm64.ResumeFlush != 0
	}
	if err != nil {
		return err
	}
	// To where the path returns.
	var ret [2]uint64
	for i, r := range []kvm.Reg{kvm.ElrEl1, kvm.SpsrEl1} {
		if ret[i], err = v.c.GetReg(r); err != nil {
			return err
		}
	}
	set(kvm.PC, ret[0])
	set(kvm.PSTATE, ret[1])
	v.flushNext = v.flushNext || flush
	return err
}

// complete lets KVM finish the exit's store, so that the vCPU is after it.
// It runs no guest code: with immediate_exit the run returns at once. A
// cancel that it swallows stays in kvmVP.cancel for the next run.
func (v *VCPU) complete() error {
	v.c.RequestExit()
	_, err := v.c.Run()
	v.c.ClearExit()
	if !errors.Is(err, unix.EINTR) {
		return fmt.Errorf("vcpu %d: completing the exit: %v", v.Index, err)
	}
	return nil
}

// WillUseKVM reports whether NewMachine would run guest code with KVM
// rather than in stub processes (which a confined process must be allowed
// to start: package lockdown).
func WillUseKVM() bool {
	switch os.Getenv("BACON_BACKEND") {
	case "kvm":
		return true
	case "ptrace", "interp":
		return false
	}
	return kvm.Open() == nil
}
