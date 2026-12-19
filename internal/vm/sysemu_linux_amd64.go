package vm

// The x86-64 part of running without a hypervisor (sysemu_linux.go).

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"golang.org/x/sys/cpu"
	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/amd64"
)

const (
	// seTrampVA is the last page a process can have (TASK_SIZE is
	// 0x7FFF_FFFF_F000). The guest cannot use it.
	seTrampVA    = 0x7FFF_FFFF_E000
	seELFMachine = 62 // EM_X86_64
	seAuditArch  = unix.AUDIT_ARCH_X86_64
	seMaxInsn    = 15 // bytes of the longest instruction
)

var (
	seSyscallInsn = []byte{0x0F, 0x05} // syscall
	seTrapInsn    = []byte{0xCC}       // int3
)

type seRegs unix.PtraceRegs

func (r *seRegs) pc() uint64 { return r.Rip }

func (r *seRegs) setCall(ip, nr uint64, args []uint64) {
	var a [6]uint64
	copy(a[:], args)
	r.Rip, r.Rax = ip, nr
	r.Rdi, r.Rsi, r.Rdx, r.R10, r.R8, r.R9 = a[0], a[1], a[2], a[3], a[4], a[5]
}

// noSyscall makes the kernel see no system call in progress, so that it
// never "restarts" one when the stub stops for a signal on its way back to
// user mode.
func (r *seRegs) noSyscall() { r.Orig_rax = ^uint64(0) }

// seLookup returns the page that va maps to in the address space with root
// and what user mode may do with it (PROT_*; 0: nothing).
func seLookup(mem *PhysMem, root, va uint64) (uint64, int) {
	if root == 0 {
		return 0, 0
	}
	d := amd64.Attach(mem, root, false).Lookup(va)
	if !amd64.Readable(d) {
		return 0, 0
	}
	prot := unix.PROT_READ
	if amd64.Writable(d) {
		prot |= unix.PROT_WRITE
	}
	if amd64.Executable(d) {
		prot |= unix.PROT_EXEC
	}
	return amd64.OA(d), prot
}

func newSEMachine(cfg Config, sys bool) (*Machine, error) {
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	// Neither the shared page cache nor host windows (GPU memory) are
	// memfds that a stub could map; cfg.Shared is left out.
	se, mem, err := newSE(cfg, sys)
	if err != nil {
		return nil, err
	}
	// The systrap stubs make CPUID fault where the CPU can, and bacon
	// answers it as with KVM. Else CPUID runs on the host, so the guest
	// uses AVX if the host has it, and cfg.NoAVX cannot be honoured.
	se.cpuid = sys && CPUIDFaults()
	avx := cpu.X86.HasAVX && !(cfg.NoAVX && se.cpuid)
	m := &Machine{machState: machState{se: se, avx: avx}, Mem: mem}
	m.vpPool.init(cfg.VCPU)
	return m, nil
}

func (m *Machine) seBind(v *VCPU, idx uint32) error {
	s, err := m.se.bind(idx)
	if err != nil {
		return err
	}
	v.stub = s
	return nil
}

func (m *Machine) seUnbind(v *VCPU) {
	m.se.unbind(v, v.Index)
	v.stub = nil
}

// seInitMode gives a newly bound VP an empty user context.
func (v *VCPU) seInitMode() error {
	s := v.stub
	b := &s.base
	s.regs = seRegs{Cs: b.Cs, Ss: b.Ss, Ds: b.Ds, Es: b.Es, Fs: b.Fs, Gs: b.Gs, Eflags: rflagsDefault}
	s.dirty = true
	r := NewUserRegs(0, 0)
	return v.seSetFP(&r)
}

// seFPSize is enough for the XSAVE image of any CPU (AMX makes it 11 KB).
const seFPSize = 16 << 10

// seGetFP reads the vector registers: as an XSAVE image if the guest has
// AVX (the host's CPUID, which it sees, says so), else an FXSAVE image.
func (v *VCPU) seGetFP(r *Regs) error {
	if v.stub.sys != nil {
		return v.stGetFP(r)
	}
	b := make([]byte, seFPSize)
	if !v.m.avx {
		if err := ptrace(unix.PTRACE_GETFPREGS, v.stub.pid, 0, unsafe.Pointer(&b[0])); err != nil {
			return err
		}
		r.GetFxsave(b)
		r.YMMH = [16][2]uint64{}
		return nil
	}
	iov := unix.Iovec{Base: &b[0]}
	iov.SetLen(len(b))
	if err := ptrace(unix.PTRACE_GETREGSET, v.stub.pid, unix.NT_X86_XSTATE, unsafe.Pointer(&iov)); err != nil {
		return err
	}
	r.GetXsave(b)
	return nil
}

// seSetFP loads the vector registers. Components that Regs does not hold
// (AVX-512) keep their contents.
func (v *VCPU) seSetFP(r *Regs) error {
	if v.stub.sys != nil {
		return v.stSetFP(r)
	}
	b := make([]byte, seFPSize)
	if !v.m.avx {
		r.PutFxsave(b)
		return ptrace(unix.PTRACE_SETFPREGS, v.stub.pid, 0, unsafe.Pointer(&b[0]))
	}
	// The kernel takes only an image of the full size, which reading
	// tells.
	iov := unix.Iovec{Base: &b[0]}
	iov.SetLen(len(b))
	if err := ptrace(unix.PTRACE_GETREGSET, v.stub.pid, unix.NT_X86_XSTATE, unsafe.Pointer(&iov)); err != nil {
		return err
	}
	// What Regs does not hold stays as it was, as on a VP of a hypervisor.
	other := binary.LittleEndian.Uint64(b[xstateBV:]) &^ xcr0AVX
	r.PutXsave(b)
	binary.LittleEndian.PutUint64(b[xstateBV:], binary.LittleEndian.Uint64(b[xstateBV:])|other)
	return ptrace(unix.PTRACE_SETREGSET, v.stub.pid, unix.NT_X86_XSTATE, unsafe.Pointer(&iov))
}

func seGPRs(r *seRegs) [16]*uint64 {
	return [16]*uint64{&r.Rax, &r.Rcx, &r.Rdx, &r.Rbx, &r.Rsp, &r.Rbp, &r.Rsi, &r.Rdi,
		&r.R8, &r.R9, &r.R10, &r.R11, &r.R12, &r.R13, &r.R14, &r.R15}
}

func (v *VCPU) seGetRegs(r *Regs) error {
	g := &v.stub.regs
	for i, p := range seGPRs(g) {
		r.GPR[i] = *p
	}
	r.RIP, r.RFLAGS, r.FSBase, r.GSBase = g.Rip, g.Eflags, g.Fs_base, g.Gs_base
	return v.seGetFP(r)
}

func (v *VCPU) seSetRegs(r *Regs) error {
	s := v.stub
	g := &s.regs
	for i, p := range seGPRs(g) {
		*p = r.GPR[i]
	}
	g.Rip, g.Eflags = r.RIP, r.RFLAGS&userFlags|rflagsDefault
	g.Fs_base, g.Gs_base = r.FSBase, r.GSBase
	s.dirty = true
	return v.seSetFP(r)
}

func (v *VCPU) seRunTrap(flush bool, t *Trap) error {
	st, err := v.seRun(flush)
	if err != nil {
		return err
	}
	g := &v.stub.regs
	if st.syscall {
		// RIP is past the instruction; SYSCALL has put it into RCX and
		// RFLAGS into R11 (as with KVM).
		rip := g.Rip - uint64(len(seSyscallInsn))
		*t = Trap{
			Kind: TrapSyscall, Nr: g.Orig_rax, Args: [6]uint64{g.Rdi, g.Rsi, g.Rdx, g.R10, g.R8, g.R9}, PC: rip,
			arch: archTrap{rip: rip, rflags: g.Eflags, vector: excInvalidOpcode, resumeRIP: rip},
		}
		return nil
	}
	a := archTrap{rip: g.Rip, rflags: g.Eflags}
	switch st.sig {
	case unix.SIGSEGV:
		a.vector = excGeneralProtect
		if (st.code == segvMapErr || st.code == segvAccErr) && !st.odd {
			a.vector = excPageFault
			a.errcode = 4 // user
			if st.present {
				a.errcode |= 1
			}
			if st.write {
				a.errcode |= 2
			}
			if st.exec {
				a.errcode |= 0x10
			}
		}
	case unix.SIGBUS:
		if st.code != busAdrAln {
			return fmt.Errorf("vcpu %d: SIGBUS (code %d) at %#x (%s)", v.Index, st.code, st.addr, v.seDebugState())
		}
		a.vector = excAlignmentCheck
	case unix.SIGILL:
		a.vector = excInvalidOpcode
	case unix.SIGFPE:
		a.vector = excFloatingPoint
		if st.code == fpeIntDivCode {
			a.vector = excDivideError
		}
	case unix.SIGTRAP:
		a.vector = excDebug
		if st.code == 0x80 { // SI_KERNEL: INT3, which traps after itself
			a.vector = excBreakpoint
			a.rip--
		}
	}
	a.resumeRIP = a.rip
	*t = Trap{arch: a, PC: a.rip}
	err = v.decode(t, exception{
		cr2: st.addr,
		sysArgs: func() ([7]uint64, error) {
			return [7]uint64{g.Rax, g.Rdi, g.Rsi, g.Rdx, g.R10, g.R8, g.R9}, nil
		},
	})
	if st.sig == unix.SIGFPE {
		t.Code = st.code // the host knows which floating point error it was
	}
	return err
}

func (v *VCPU) seReturnSyscall(t *Trap, ret uint64) {
	g := &v.stub.regs
	next := t.arch.rip + uint64(len(seSyscallInsn))
	g.Rip, g.Rax, g.Rcx, g.R11 = next, ret, next, t.arch.rflags
	v.stub.dirty = true
}

func (v *VCPU) seDebugState() string {
	g := &v.stub.regs
	if vp := v.stub.sys; vp != nil {
		pid, mapped := 0, -1
		if p := vp.proc.Load(); p != nil {
			pid = p.pid
		}
		return fmt.Sprintf("rip=%#x rsp=%#x rflags=%#x root=%#x stub=%d mapped=%d", g.Rip, g.Rsp, g.Eflags, v.wantRoot, pid, mapped)
	}
	return fmt.Sprintf("rip=%#x rsp=%#x rflags=%#x root=%#x stub=%d mapped=%d", g.Rip, g.Rsp, g.Eflags, v.stub.root, v.stub.pid, len(v.stub.mapped))
}
