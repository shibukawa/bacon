package vm

import (
	"fmt"
	"os"
	"runtime"
	"sync/atomic"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/hvf"
)

// The Hypervisor.framework part of an arm64 machine (see vm_arm64.go).
//
// A framework vCPU belongs to the thread that created it, and a thread can
// have only one. So a VP index of the pool is only a slot: the thread that
// takes it creates a vCPU for it (bindVP) and destroys it when it gives the
// slot up (unbindVP), which costs some 35 us. Threads give their VP up only
// when another thread needs one (see vpPool), so this is rare.

// hasFastCalls: the EL1 stub answers getpid() and its kin (fast_arm64.go).
const hasFastCalls = true

type machState struct {
	hv  *hvf.VM
	ids []atomic.Uint64 // per VP index: the vCPU's ID + 1 while it is bound
	ip  *ipMachine      // set for the interpreter (interp_arm64.go)
	st  *stubMachine    // and for the stub backend (stub_darwin_arm64.go)
}

type vpState struct {
	c     *hvf.VCPU
	vtOff uint64 // guest counter = host counter - vtOff
	ip    *ipVP
}

var hvfRegs = [numRegs]hvf.Reg{
	rSP0: hvf.SpEl0, rSP1: hvf.SpEl1, rPC: hvf.Pc, rPSTATE: hvf.Cpsr,
	rELR1: hvf.ElrEl1, rSPSR1: hvf.SpsrEl1, rESR1: hvf.EsrEl1, rFAR1: hvf.FarEl1,
	rTPIDR0: hvf.TpidrEl0, rTPIDR1: hvf.TpidrEl1, rFPCR: hvf.Fpcr, rFPSR: hvf.Fpsr,
	rSCTLR1: hvf.SctlrEl1, rTCR1: hvf.TcrEl1, rMAIR1: hvf.MairEl1, rCPACR1: hvf.CpacrEl1,
	rTTBR0: hvf.Ttbr0El1, rTTBR1: hvf.Ttbr1El1, rVBAR1: hvf.VbarEl1, rCNTKCTL1: hvf.CntkctlEl1,
}

func init() {
	for i := 0; i < 31; i++ {
		hvfRegs[rX(i)] = hvf.Xn(i)
	}
}

// MayStartProcesses reports whether guest code may run in processes that
// bacon starts.
func MayStartProcesses() bool { return true }

// usesStub reports whether NewMachine runs guest code in the stub process:
// when asked to, or on a Mac that cannot create VMs (a virtual one: CI
// runners) if there is a stub. A bacon without the entitlement is a mistake
// to report, not a reason to use the stub.
func usesStub() bool {
	if UseInterpreter() {
		return false
	}
	if UseStub() {
		return true
	}
	err := hvf.Unavailable()
	if err == nil || err == hvf.ErrNotSigned || os.Getenv("BACON_BACKEND") != "" {
		return false
	}
	_, perr := stubPath()
	return perr == nil
}

func NewMachine(cfg Config) (*Machine, error) {
	if UseInterpreter() {
		return newInterpMachine(cfg)
	}
	if usesStub() {
		return newStubMachine(cfg)
	}
	if err := hvf.Unavailable(); err != nil {
		return nil, err
	}
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	if n := hvf.MaxVCPUs(); n > 0 && cfg.VCPU > n {
		cfg.VCPU = n
	}
	// The framework maps memory in host pages (16 KB).
	hostPage := uint64(os.Getpagesize())
	cfg.RAM = (cfg.RAM + hostPage - 1) &^ (hostPage - 1)
	ipa := hvf.MaxIPABits()
	if RAMBase+cfg.RAM > 1<<uint(ipa) {
		return nil, fmt.Errorf("RAM %d exceeds %d-bit IPA", cfg.RAM, ipa)
	}
	hv, err := hvf.NewVM(ipa)
	if err != nil {
		return nil, err
	}
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		hv.Close()
		return nil, err
	}
	host := mem.HostAddr()
	mem.setRAMHooks(func(off, size uint64) error {
		return hv.Map(host+uintptr(off), RAMBase+off, size, mapRead|mapWrite|mapExecute)
	}, func(off, size uint64) error { return hv.Unmap(RAMBase+off, size) })
	top := uint64(1) << uint(ipa)
	if cfg.Shared != nil {
		mem.attachShared(cfg.Shared, top, hv.Map)
	}
	mem.setWindowHooks(hv.Map, hv.Unmap, top)
	m := &Machine{
		machState: machState{hv: hv, ids: make([]atomic.Uint64, cfg.VCPU)},
		Mem:       mem, tcr: arm64.TCR(arm64.IPSForBits(ipa)),
	}
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	go mem.remapLoop()
	return m, nil
}

// Close destroys the VM. Threads must have released their vCPUs.
func (m *Machine) Close() {
	m.Mem.StopRelease()
	if m.hv != nil {
		m.hv.Close()
	}
	if m.st != nil {
		m.st.close()
	}
	m.Mem.Close()
}

// bindVP creates the vCPU for slot idx on the calling thread, which stays
// locked to the goroutine until unbindVP.
func (m *Machine) bindVP(v *VCPU, idx uint32) error {
	if m.ip != nil {
		m.ipBind(v, idx)
		if m.st != nil {
			p, err := m.st.proc(idx)
			if err != nil {
				m.ipUnbind(v)
				return err
			}
			v.ip.native = p
			// The stub's thread may hold another guest thread's vector
			// registers: the first run writes this one's.
			v.ip.vDirty = true
		}
		return nil
	}
	runtime.LockOSThread()
	c, err := hvf.NewVCPU()
	if err != nil {
		runtime.UnlockOSThread()
		return err
	}
	off, err := c.VTimerOffset()
	if err != nil {
		c.Close()
		runtime.UnlockOSThread()
		return err
	}
	v.c, v.vtOff = c, off
	m.ids[idx].Store(c.ID() + 1)
	return nil
}

// unbindVP destroys v's vCPU; it must run on the thread of bindVP.
func (m *Machine) unbindVP(v *VCPU) {
	if m.ip != nil {
		m.ipUnbind(v)
		return
	}
	m.ids[v.Index].Store(0)
	v.c.Close()
	v.c = nil
	runtime.UnlockOSThread()
}

// cancelVP makes the vCPU of slot i leave the guest. A cancel that misses
// (the slot changed hands, or the vCPU is not running) is harmless: an
// early one makes the next run return at once, which every thread
// tolerates.
func (m *Machine) cancelVP(i uint32) error {
	if m.ip != nil {
		m.ipCancel(i)
		if m.st != nil {
			m.st.mu.Lock()
			p := m.st.procs[i]
			m.st.mu.Unlock()
			if p != nil {
				p.cancel()
			}
		}
		return nil
	}
	if id := m.ids[i].Load(); id != 0 {
		return hvf.ExitVCPU(id - 1)
	}
	return nil
}

// afterLoad has nothing to do: the stub in a checkpoint's RAM is this one.
func (m *Machine) afterLoad() error { return nil }

func (v *VCPU) hvInit() error { return nil }

func hvfNames(names []reg, buf *[48]hvf.Reg) []hvf.Reg {
	n := buf[:len(names)]
	for i, r := range names {
		n[i] = hvfRegs[r]
	}
	return n
}

func (v *VCPU) getRegs(names []reg, vals []uint64) error {
	if v.ip != nil {
		v.ip.getRegs(names, vals)
		return nil
	}
	var buf [48]hvf.Reg
	return v.c.GetRegs(hvfNames(names, &buf), vals)
}

func (v *VCPU) setRegs(names []reg, vals []uint64) error {
	if v.ip != nil {
		v.ip.setRegs(names, vals)
		return nil
	}
	var buf [48]hvf.Reg
	return v.c.SetRegs(hvfNames(names, &buf), vals)
}

func (v *VCPU) getQ(q *[32][2]uint64) error {
	if v.ip != nil {
		v.ip.getQ(q)
		return nil
	}
	return v.c.GetQ(q)
}

func (v *VCPU) setQ(q *[32][2]uint64) error {
	if v.ip != nil {
		v.ip.setQ(q)
		return nil
	}
	return v.c.SetQ(q)
}

// HostCounter returns the host counter that the guest's virtual counter
// follows: mach_absolute_time. (CNTVCT_EL0 of a host process differs from it
// by the time the host slept, and the difference grows with each sleep.)
func HostCounter() uint64 { return hvf.AbsoluteTime() }

// GuestCounter returns the guest's virtual counter (CNTVCT_EL0). The
// framework does not report its value at the exit, so this is the value
// now, which still bounds the offset that the clock calibration measures.
func (v *VCPU) GuestCounter() (uint64, error) { return HostCounter() - v.vtOff, nil } // 0 for the interpreter

// hvPastHvc makes the stubbed vCPU continue after its hvc. The framework
// leaves PC after the hvc already, at the stub's post-hvc path.
func (v *VCPU) hvPastHvc() {
	if v.ip != nil {
		v.ip.pastHvc(v.scratch)
	}
}

const ecHVC64 = 0x16

func (v *VCPU) hvRun(e *vpExit) error {
	if v.ip != nil {
		return v.ip.run(v, e)
	}
	var x hvf.Exit
	if err := v.c.Run(&x); err != nil {
		return err
	}
	switch x.Reason {
	case hvf.ExitException:
		if arm64.ESRClass(x.Syndrome) == ecHVC64 {
			e.kind, e.imm, e.x = exitHvc, uint16(x.Syndrome), x.X
			return nil
		}
		var st [2]uint64
		v.getRegs([]reg{rPC, rPSTATE}, st[:])
		e.kind = exitOther
		e.desc = fmt.Sprintf("unexpected exception at pc=%#x cpsr=%#x (esr=%#x va=%#x pa=%#x)", st[0], st[1], x.Syndrome, x.VA, x.PA)
	case hvf.ExitCanceled, hvf.ExitVTimer:
		e.kind = exitCanceled
	default:
		e.kind = exitOther
		e.desc = fmt.Sprintf("unexpected exit reason %d", x.Reason)
	}
	return nil
}

// OnLockedThread reports that v's vCPU is on the OS thread of its goroutine,
// which stays locked to it (Hypervisor.framework's vCPUs belong to the
// thread that made them).
func (v *VCPU) OnLockedThread() bool { return v.ip == nil && v.c != nil && !v.parked }

// LocksThreads reports that a thread is locked to its OS thread while it
// has a VP, and only then (bindVP): its threads need no lock of their own.
// The interpreter and the stub backend run guest code elsewhere.
func (m *Machine) LocksThreads() bool { return m.ip == nil }
