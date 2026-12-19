package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

func syscallRet(r *vm.Regs) uint64 { return r.X[0] }

func syscallArgs(r *vm.Regs) (a [6]uint64) {
	copy(a[:], r.X[:])
	return a
}

// showSyscall makes r what a tracer sees in the middle of a system call.
func (t *Thread) showSyscall(r *vm.Regs) { r.FinishSyscall(&t.exc) }

// showEntry and showExit do so for the stops before and after a call, which
// x7 tells apart. The program gets its own x7 back (see setRegSet).
func (t *Thread) showEntry(r *vm.Regs) { t.showSyscall(r) }
func showExit(r *vm.Regs)              {}

// showRestart makes r what a tracer sees after a system call that is to run
// again: the call has not started yet.
func (t *Thread) showRestart(r *vm.Regs) { r.RewindSyscall(&t.exc) }

// tracedRestart returns whether the system call is still to run again, as
// restart says, after the tracer has changed the registers.
func (t *Thread) tracedRestart(tr *tracee, restart uint64) uint64 {
	if restart == 0 {
		return 0
	}
	r := &tr.regs
	call := *r
	call.RewindSyscall(&t.exc)
	if r.PC != call.PC || r.X[0] != call.X[0] {
		return 0 // elsewhere now, or the call runs with another argument
	}
	// As it was before the stop, for the rest of deliverSignals.
	r.PC += syscallLen
	r.X[0] = restart
	if err := t.vcpu.SetRegs(r); err != nil {
		t.fatal(err)
	}
	return restart
}

// regSet returns a register set of a stopped thread, or nil.
func (tr *tracee) regSet(typ uint64, v *vm.VCPU) []byte {
	le := binary.LittleEndian
	r := &tr.regs
	var b []byte
	switch typ {
	case ntPrstatus: // struct user_pt_regs
		for i, x := range r.X {
			if i == 7 && (tr.op == stopEntry || tr.op == stopExit) {
				x = uint64(tr.op - stopEntry)
			}
			b = le.AppendUint64(b, x)
		}
		for _, x := range []uint64{r.SP, r.PC, r.PSTATE} {
			b = le.AppendUint64(b, x)
		}
	case ntPrfpreg: // struct user_fpsimd_state
		for _, q := range r.V {
			b = le.AppendUint64(le.AppendUint64(b, q[0]), q[1])
		}
		b = le.AppendUint32(le.AppendUint32(b, uint32(r.FPSR)), uint32(r.FPCR))
		b = le.AppendUint64(b, 0)
	case ntARMTLS:
		b = le.AppendUint64(b, r.TPIDR)
	case ntARMSyscall:
		b = le.AppendUint32(b, uint32(tr.call))
	case ntARMBreak, ntARMWatch: // an ARMv8 that has none
		b = le.AppendUint64(b, 6<<8)
	}
	return b
}

func (tr *tracee) setRegSet(typ uint64, b []byte, v *vm.VCPU) error {
	le := binary.LittleEndian
	r := &tr.regs
	switch typ {
	case ntPrstatus:
		for i := 0; i+8 <= len(b); i += 8 {
			x := le.Uint64(b[i:])
			switch n := i / 8; {
			case n == 7 && (tr.op == stopEntry || tr.op == stopExit):
			case n < 31:
				r.X[n] = x
			case n == 31:
				r.SP = x
			case n == 32:
				r.PC = x
			case n == 33:
				r.PSTATE = x & 0xF0000000 // NZCV only, EL0t
			}
		}
	case ntPrfpreg:
		for i := 0; i+8 <= len(b) && i < 512; i += 8 {
			r.V[i/16][i/8%2] = le.Uint64(b[i:])
		}
		if len(b) >= 520 {
			r.FPSR, r.FPCR = uint64(le.Uint32(b[512:])), uint64(le.Uint32(b[516:]))
		}
	case ntARMTLS:
		if len(b) == 8 {
			r.TPIDR = le.Uint64(b)
		}
	case ntARMSyscall:
		if len(b) == 4 {
			tr.call = int64(int32(le.Uint32(b)))
		}
	default:
		return EINVAL
	}
	return nil
}

func (t *Thread) archPtrace(tr *tracee, req int64, addr, data uint64) (uint64, bool) { return 0, false }

// singleStep executes one instruction, if it can: the processor is not asked
// to, the interpreter does it. It returns false for an instruction that the
// processor has to run, because it leaves the program.
func (t *Thread) singleStep() bool {
	var r vm.Regs
	if err := t.vcpu.GetRegs(&r); err != nil {
		t.fatal(err)
		return true
	}
	as := t.P.MM
	for range 4 { // an instruction may touch some pages that are not there yet
		// In the guest, for those that change its mappings (kickOthers).
		t.inGuest.Store(true)
		f, done := t.P.k.M.Step(as.TTBR0(), &r)
		t.exits.Add(1)
		t.inGuest.Store(false)
		if done {
			if err := t.vcpu.SetRegs(&r); err != nil {
				t.fatal(err)
				return true
			}
			t.stepTrap()
			return true
		}
		if f == nil || as.HandleFault(f.Addr, f.Write, f.Exec) != mm.FaultHandled {
			return false
		}
		as.ReleasePendingAt(as.TLBGen.Load())
	}
	return false
}

// stepDone has nothing to undo after the processor has run.
func (t *Thread) stepDone() {}
