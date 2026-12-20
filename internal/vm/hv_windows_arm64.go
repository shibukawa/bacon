package vm

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/whp"
)

// The Windows Hypervisor Platform part of an arm64 machine (see vm_arm64.go).

const hasFastCalls = true

type machState struct {
	Part *whp.Partition
	ip   *ipMachine   // set for the interpreter (interp_arm64.go), instead of Part
	st   *stubMachine // and for the stub backend (stub_windows_arm64.go)
}

type vpState struct {
	ctx whp.ExitContext
	ip  *ipVP
}

var whpRegs = [numRegs]whp.Reg{
	rSP0: whp.SpEl0, rSP1: whp.SpEl1, rPC: whp.Pc, rPSTATE: whp.Pstate,
	rELR1: whp.ElrEl1, rSPSR1: whp.SpsrEl1, rESR1: whp.EsrEl1, rFAR1: whp.FarEl1,
	rTPIDR0: whp.TpidrEl0, rTPIDR1: whp.TpidrEl1, rFPCR: whp.Fpcr, rFPSR: whp.Fpsr,
	rSCTLR1: whp.SctlrEl1, rTCR1: whp.TcrEl1, rMAIR1: whp.MairEl1, rCPACR1: whp.CpacrEl1,
	rTTBR0: whp.Ttbr0El1, rTTBR1: whp.Ttbr1El1, rVBAR1: whp.VbarEl1, rCNTKCTL1: whp.CntkctlEl1,
}

func init() {
	for i := 0; i < 31; i++ {
		whpRegs[rX(i)] = whp.Xn(i)
	}
}

func whpNames(names []reg) []whp.Reg {
	n := make([]whp.Reg, len(names))
	for i, r := range names {
		n[i] = whpRegs[r]
	}
	return n
}

var fpNames = func() []whp.Reg {
	n := make([]whp.Reg, 32)
	for i := range n {
		n[i] = whp.Qn(i)
	}
	return n
}()

// MayStartProcesses reports whether NewMachine would run guest code in stub
// processes (which a confined process must be allowed to start: package
// lockdown).
func MayStartProcesses() bool {
	return !UseInterpreter() && (UseStub() || !whp.Present() && os.Getenv("BACON_BACKEND") == "")
}

func NewMachine(cfg Config) (*Machine, error) {
	if UseInterpreter() {
		return newInterpMachine(cfg)
	}
	if MayStartProcesses() {
		// Without WHP (CI runners, Windows in a VM without nested
		// virtualization), guest code runs in stub processes.
		return newStubMachine(cfg)
	}
	if !whp.Present() {
		return nil, errors.New("Windows Hypervisor Platform is not available (enable the \"Windows Hypervisor Platform\" optional feature)")
	}
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	ipa := whp.IPABits()
	if RAMBase+cfg.RAM > 1<<uint(ipa) {
		return nil, fmt.Errorf("RAM %d exceeds %d-bit IPA", cfg.RAM, ipa)
	}
	part, err := whp.NewPartition(cfg.VCPU)
	if err != nil {
		return nil, err
	}
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		part.Close()
		return nil, err
	}
	host := mem.HostAddr()
	mem.setRAMHooks(func(off, size uint64) error {
		return part.MapGpa(host+uintptr(off), RAMBase+off, size, whp.MapRead|whp.MapWrite|whp.MapExecute)
	}, func(off, size uint64) error { return part.UnmapGpa(RAMBase+off, size) })
	top := uint64(1) << uint(whp.IPABits())
	if cfg.Shared != nil {
		mem.attachShared(cfg.Shared, top, part.MapGpa)
	}
	mem.setWindowHooks(part.MapGpa, part.UnmapGpa, top)
	m := &Machine{machState: machState{Part: part}, Mem: mem, tcr: arm64.TCR(arm64.IPSForBits(ipa))}
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

func (m *Machine) Close() {
	m.Mem.StopRelease()
	if m.Part != nil {
		m.Part.Close()
	}
	if m.st != nil {
		m.st.close()
	}
	m.Mem.Close()
	if m.st != nil {
		m.st.closeRAM()
	}
}

// A WHP partition has all its VPs from the start (see whp.NewPartition), and
// any thread may run any of them.

// bindVP makes VP idx usable by v's thread.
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
			// The stubs' threads may hold another guest thread's vector
			// registers: the first run writes this one's.
			v.ip.vDirty = true
		}
	}
	return nil
}

// unbindVP is called before v's VP goes back to the pool.
func (m *Machine) unbindVP(v *VCPU) {
	if m.ip != nil {
		m.ipUnbind(v)
	}
}

// cancelVP makes VP i leave the guest.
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
	return m.Part.Cancel(i)
}

// afterLoad has nothing to do: the stub in a checkpoint's RAM is this one.
func (m *Machine) afterLoad() error { return nil }

// hvInit prepares the VP for initMode.
func (v *VCPU) hvInit() error {
	if v.ip != nil {
		return nil
	}
	// Secondary VPs start parked (waiting for PSCI CPU_ON); wake it.
	m := v.m
	var act [1]uint64
	if err := m.Part.GetRegs(v.Index, []whp.Reg{whp.InternalActivityState}, act[:]); err == nil && act[0] != 0 {
		if err := m.Part.SetRegs(v.Index, []whp.Reg{whp.InternalActivityState}, []uint64{0}); err != nil {
			return err
		}
	}
	return nil
}

func (v *VCPU) getRegs(names []reg, vals []uint64) error {
	if v.ip != nil {
		v.ip.getRegs(names, vals)
		return nil
	}
	return v.m.Part.GetRegs(v.Index, whpNames(names), vals)
}

func (v *VCPU) setRegs(names []reg, vals []uint64) error {
	if v.ip != nil {
		v.ip.setRegs(names, vals)
		return nil
	}
	return v.m.Part.SetRegs(v.Index, whpNames(names), vals)
}

func (v *VCPU) getQ(q *[32][2]uint64) error {
	if v.ip != nil {
		v.ip.getQ(q)
		return nil
	}
	return v.m.Part.GetRegs128(v.Index, fpNames, q[:])
}

func (v *VCPU) setQ(q *[32][2]uint64) error {
	if v.ip != nil {
		v.ip.setQ(q)
		return nil
	}
	return v.m.Part.SetRegs128(v.Index, fpNames, q[:])
}

// HostCounter returns the host counter that the guest's virtual counter
// follows (at a fixed offset).
func HostCounter() uint64 { return arm64.HostCounter() }

// GuestCounter returns the partition's virtual counter (CNTVCT_EL0) as of
// the vCPU's last exit. The vCPU must be stopped. The interpreter's counter
// is the host's.
func (v *VCPU) GuestCounter() (uint64, error) {
	if v.ip != nil {
		return HostCounter(), nil
	}
	var c [1]uint64
	err := v.m.Part.GetRegs(v.Index, []whp.Reg{whp.CntvctEl0}, c[:])
	return c[0], err
}

var procFlushInstructionCache = syscall.NewLazyDLL("kernel32.dll").NewProc("FlushInstructionCache")

// hvPastHvc makes the stubbed vCPU continue after its hvc. WHP leaves PC at
// the hvc, so it is replaced by a branch to the instruction after it, which
// the stub puts back.
func (v *VCPU) hvPastHvc() {
	if v.ip != nil {
		v.ip.pastHvc(v.scratch)
		return
	}
	site := unsafe.Pointer(&v.vec[arm64.VCPUSiteOff])
	atomic.StoreUint32((*uint32)(site), arm64.VCPUSiteJmp)
	// Clean and invalidate to the point of unification for all cores (the
	// VP may run anywhere); entering the guest synchronizes the context.
	procFlushInstructionCache.Call(^uintptr(0), uintptr(site), 4)
}

func (v *VCPU) hvRun(e *vpExit) error {
	if v.ip != nil {
		return v.ip.run(v, e)
	}
	for again := 0; ; again++ {
		if err := v.m.Part.Run(v.Index, &v.ctx); err != nil {
			return err
		}
		if r := v.ctx.Reason(); r == whp.ExitHypercall || r == whp.ExitCanceled || again > 16 || !v.m.Mem.detached(v.ctx.Gpa()) {
			break
		}
	}
	switch c := &v.ctx; c.Reason() {
	case whp.ExitHypercall:
		e.kind, e.imm = exitHvc, c.HvcImm()
		for i := range e.x {
			e.x[i] = c.HvcX(i)
		}
	case whp.ExitCanceled:
		e.kind = exitCanceled
	default:
		e.kind = exitOther
		e.desc = fmt.Sprintf("unexpected exit %#x at pc=%#x cpsr=%#x (gpa=%#x syndrome=%#x)",
			c.Reason(), c.Pc(), c.Cpsr(), c.Gpa(), c.Syndrome())
	}
	return nil
}
