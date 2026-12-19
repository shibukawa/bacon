package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vm"
)

const (
	ptracePeekUser  = 3
	ptracePokeUser  = 6
	ptraceGetRegs   = 12
	ptraceSetRegs   = 13
	ptraceGetFPRegs = 14
	ptraceSetFPRegs = 15
	ptraceArchPrctl = 30

	flagTF = 1 << 8

	userRegsSize = 27 * 8 // struct user_regs_struct
	userSize     = 912    // struct user
)

func syscallRet(r *vm.Regs) uint64 { return r.GPR[vm.RAX] }

func syscallArgs(r *vm.Regs) [6]uint64 {
	g := &r.GPR
	return [6]uint64{g[vm.RDI], g[vm.RSI], g[vm.RDX], g[vm.R10], g[vm.R8], g[vm.R9]}
}

// showSyscall makes r what a tracer sees in the middle of a system call.
func (t *Thread) showSyscall(r *vm.Regs) {
	r.FinishSyscall(&t.exc)
	r.GPR[vm.RAX] = errno(ENOSYS)
}

// showEntry and showExit do so for the stops before and after a call.
func (t *Thread) showEntry(r *vm.Regs) { t.showSyscall(r) }
func showExit(*vm.Regs)                {}

// showRestart makes r what a tracer sees after a system call that is to run
// again: RAX says so already.
func (t *Thread) showRestart(*vm.Regs) {}

// tracedRestart returns whether the system call is still to run again, as
// restart says, after the tracer has changed the registers. It can also have
// put back those of an interrupted call, after running other code.
func (t *Thread) tracedRestart(tr *tracee, restart uint64) uint64 {
	r := &tr.regs
	rax := r.GPR[vm.RAX]
	if tr.call < 0 {
		return 0
	}
	if rax == restart && r.RIP == t.exc.PC+syscallLen {
		return restart
	}
	switch rax {
	case errno(ERESTARTSYS), errno(ERESTARTNOINTR), errno(ERESTARTNOHAND):
		r.RIP -= syscallLen
		r.GPR[vm.RAX] = uint64(tr.call)
		if err := t.vcpu.SetRegs(r); err != nil {
			t.fatal(err)
		}
	}
	return 0
}

// userRegs are the registers in the order of struct user_regs_struct; -1
// stands for one that is not in GPR.
var userRegs = [...]int{vm.R15, vm.R14, vm.R13, vm.R12, vm.RBP, vm.RBX, vm.R11, vm.R10, vm.R9, vm.R8,
	vm.RAX, vm.RCX, vm.RDX, vm.RSI, vm.RDI, -1, -1, -1, -1, vm.RSP, -1, -1, -1, -1, -1, -1, -1}

const (
	userOrigRAX = 15
	userRIP     = 16
	userCS      = 17
	userEFLAGS  = 18
	userSS      = 20
	userFSBase  = 21
	userGSBase  = 22
)

func (tr *tracee) userRegs() []byte {
	r := &tr.regs
	b := make([]byte, 0, userRegsSize)
	for i, g := range userRegs {
		var x uint64
		switch i {
		case userOrigRAX:
			x = uint64(tr.call)
		case userRIP:
			x = r.RIP
		case userCS:
			x = 0x33
		case userEFLAGS:
			x = r.RFLAGS
		case userSS:
			x = 0x2B
		case userFSBase:
			x = r.FSBase
		case userGSBase:
			x = r.GSBase
		default:
			if g >= 0 {
				x = r.GPR[g]
			}
		}
		b = binary.LittleEndian.AppendUint64(b, x)
	}
	return b
}

func (tr *tracee) setUserRegs(b []byte) error {
	r := &tr.regs
	for i, g := range userRegs {
		if len(b) < 8 {
			break
		}
		x := binary.LittleEndian.Uint64(b)
		b = b[8:]
		switch i {
		case userOrigRAX:
			tr.call = int64(x)
		case userRIP:
			r.RIP = x
		case userEFLAGS:
			r.RFLAGS = r.RFLAGS&^fixEflags | x&fixEflags
		case userFSBase, userGSBase:
			if x >= 0x0000_8000_0000_0000 {
				return EIO
			}
			if i == userFSBase {
				r.FSBase = x
			} else {
				r.GSBase = x
			}
		default:
			if g >= 0 {
				r.GPR[g] = x
			}
		}
	}
	return nil
}

// regSet returns a register set of a stopped thread, or nil.
func (tr *tracee) regSet(typ uint64, v *vm.VCPU) []byte {
	switch typ {
	case ntPrstatus:
		return tr.userRegs()
	case ntPrfpreg:
		b := make([]byte, vm.FxsaveSize)
		tr.regs.PutFxsave(b)
		return b
	case ntXState:
		if v.HasAVX() {
			b := make([]byte, vm.XsaveSize)
			tr.regs.PutXsave(b)
			binary.LittleEndian.PutUint64(b[464:], xfeatures) // XCR0, for debuggers
			return b
		}
	}
	return nil
}

func (tr *tracee) setRegSet(typ uint64, b []byte, v *vm.VCPU) error {
	switch typ {
	case ntPrstatus:
		return tr.setUserRegs(b)
	case ntPrfpreg:
		if len(b) != vm.FxsaveSize {
			return EINVAL
		}
		tr.regs.GetFxsave(b)
		return nil
	case ntXState:
		if len(b) != vm.XsaveSize {
			return EINVAL
		}
		tr.regs.GetXsave(b)
		return nil
	}
	return EINVAL
}

// archPtrace handles the requests that only exist on this architecture.
func (t *Thread) archPtrace(tr *tracee, req int64, addr, data uint64) (uint64, bool) {
	mem := t.P.MM
	le := binary.LittleEndian
	get := func(b []byte) (uint64, bool) { return errno(mem.CopyOut(data, b)), true }
	set := func(typ uint64, n int) (uint64, bool) {
		b := make([]byte, n)
		if err := mem.CopyIn(data, b); err != nil {
			return errno(EFAULT), true
		}
		if err := tr.setRegSet(typ, b, tr.t.vcpu); err != nil {
			return errno(err), true
		}
		tr.dirty = true
		return 0, true
	}
	switch req {
	case ptraceGetRegs:
		return get(tr.userRegs())
	case ptraceSetRegs:
		return set(ntPrstatus, userRegsSize)
	case ptraceGetFPRegs:
		return get(tr.regSet(ntPrfpreg, tr.t.vcpu))
	case ptraceSetFPRegs:
		return set(ntPrfpreg, vm.FxsaveSize)
	case ptracePeekUser:
		if addr&7 != 0 || addr >= userSize {
			return errno(EIO), true
		}
		if addr < userRegsSize {
			return get(tr.userRegs()[addr : addr+8])
		}
		return get(make([]byte, 8)) // there are no debug registers
	case ptracePokeUser:
		if addr&7 != 0 || addr >= userRegsSize {
			return errno(EIO), true
		}
		b := tr.userRegs()
		le.PutUint64(b[addr:], data)
		if err := tr.setUserRegs(b); err != nil {
			return errno(err), true
		}
		tr.dirty = true
		return 0, true
	case ptraceArchPrctl:
		r := &tr.regs
		switch data { // here data is the code and addr the argument
		case archGetFS:
			return errno(mem.CopyOut(addr, le.AppendUint64(nil, r.FSBase))), true
		case archGetGS:
			return errno(mem.CopyOut(addr, le.AppendUint64(nil, r.GSBase))), true
		case archSetFS, archSetGS:
			if addr >= 0x0000_8000_0000_0000 {
				return errno(EPERM), true
			}
			if data == archSetFS {
				r.FSBase = addr
			} else {
				r.GSBase = addr
			}
			tr.dirty = true
			return 0, true
		}
		return errno(EINVAL), true
	}
	return 0, false
}

// singleStep makes the processor stop after the next instruction. It returns
// false: that has to run now.
func (t *Thread) singleStep() bool {
	t.setTF(true)
	return false
}

// stepDone undoes singleStep after the processor has run.
func (t *Thread) stepDone() {
	if t.stepping() {
		t.setTF(false)
		t.exc.ClearTF()
	}
}

func (t *Thread) setTF(on bool) {
	var r vm.Regs
	err := t.vcpu.GetRegs(&r)
	if err == nil {
		r.RFLAGS &^= flagTF
		if on {
			r.RFLAGS |= flagTF
		}
		err = t.vcpu.SetRegs(&r)
	}
	if err != nil {
		t.fatal(err)
	}
}
