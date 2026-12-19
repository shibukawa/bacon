package kernel

import (
	"encoding/binary"
	"fmt"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vm"
)

// Seccomp: programs restrict which system calls their threads may make, with
// filters in classic BPF.

const (
	seccompModeStrict = 1
	seccompModeFilter = 2

	secRetKillProcess = 0x80000000
	secRetKillThread  = 0x00000000
	secRetTrap        = 0x00030000
	secRetErrno       = 0x00050000
	secRetUserNotif   = 0x7fc00000
	secRetTrace       = 0x7ff00000
	secRetLog         = 0x7ffc0000
	secRetAllow       = 0x7fff0000
	secRetAction      = 0xffff0000
	secRetData        = 0x0000ffff
)

// seccomp is what a thread is restricted to. It does not change once a thread
// has it: another filter makes another one.
type seccomp struct {
	strict bool
	prog   []bpfInsn
	prev   *seccomp // filters installed before
}

type bpfInsn struct {
	Code   uint16
	JT, JF uint8
	K      uint32
}

// Classic BPF, as far as seccomp allows it.
const (
	bpfLD, bpfLDX, bpfST, bpfSTX, bpfALU, bpfJMP, bpfRET, bpfMISC = 0, 1, 2, 3, 4, 5, 6, 7

	bpfIMM, bpfABS, bpfMEM, bpfLEN = 0x00, 0x20, 0x60, 0x80
	bpfX                           = 0x08
)

const seccompDataLen = 64 // struct seccomp_data

// checkBPF verifies a filter, which makes running it safe: it only jumps
// forward, within the program, and ends with a return.
func checkBPF(prog []bpfInsn) bool {
	if len(prog) == 0 || len(prog) > 4096 {
		return false
	}
	for i, in := range prog {
		left := uint32(len(prog) - i - 1)
		switch in.Code {
		case bpfLD | bpfABS:
			if in.K&3 != 0 || in.K >= seccompDataLen {
				return false
			}
		case bpfLD | bpfIMM, bpfLDX | bpfIMM, bpfLD | bpfLEN, bpfLDX | bpfLEN:
		case bpfLD | bpfMEM, bpfLDX | bpfMEM, bpfST, bpfSTX:
			if in.K >= 16 {
				return false
			}
		case bpfRET, bpfRET | 0x10: // K, A
		case bpfMISC, bpfMISC | 0x80: // TAX, TXA
		case bpfJMP: // JA
			if in.K >= left {
				return false
			}
		default:
			op, src := in.Code&0xf0, in.Code&bpfX
			switch in.Code &^ (0xf0 | bpfX) {
			case bpfALU:
				switch {
				case op > 0xa0, op == 0x90: // no MOD here
					return false
				case op == 0x30 && src == 0 && in.K == 0: // DIV
					return false
				case (op == 0x60 || op == 0x70) && src == 0 && in.K >= 32: // LSH, RSH
					return false
				}
			case bpfJMP:
				if op == 0 || op > 0x40 || uint32(in.JT) >= left || uint32(in.JF) >= left {
					return false
				}
			default:
				return false
			}
		}
	}
	return prog[len(prog)-1].Code&7 == bpfRET
}

// runBPF runs a filter that checkBPF accepts.
func runBPF(prog []bpfInsn, data *[seccompDataLen]byte) uint32 {
	var a, x uint32
	var mem [16]uint32
	for pc := 0; pc < len(prog); pc++ {
		in := &prog[pc]
		src := in.K
		if in.Code&bpfX != 0 {
			src = x
		}
		switch in.Code & 7 {
		case bpfLD, bpfLDX:
			var v uint32
			switch in.Code & 0xe0 {
			case bpfIMM:
				v = in.K
			case bpfABS:
				v = binary.LittleEndian.Uint32(data[in.K:])
			case bpfMEM:
				v = mem[in.K]
			case bpfLEN:
				v = seccompDataLen
			}
			if in.Code&7 == bpfLD {
				a = v
			} else {
				x = v
			}
		case bpfST:
			mem[in.K] = a
		case bpfSTX:
			mem[in.K] = x
		case bpfALU:
			switch in.Code & 0xf0 {
			case 0x00:
				a += src
			case 0x10:
				a -= src
			case 0x20:
				a *= src
			case 0x30:
				if src == 0 {
					return 0
				}
				a /= src
			case 0x40:
				a |= src
			case 0x50:
				a &= src
			case 0x60:
				a <<= src & 31
			case 0x70:
				a >>= src & 31
			case 0x80:
				a = -a
			case 0xa0:
				a ^= src
			}
		case bpfJMP:
			var ok bool
			switch in.Code & 0xf0 {
			case 0x00:
				pc += int(in.K)
				continue
			case 0x10:
				ok = a == src
			case 0x20:
				ok = a > src
			case 0x30:
				ok = a >= src
			case 0x40:
				ok = a&src != 0
			}
			if ok {
				pc += int(in.JT)
			} else {
				pc += int(in.JF)
			}
		case bpfRET:
			if in.Code&0x18 == 0x10 {
				return a
			}
			return in.K
		case bpfMISC:
			if in.Code&0x80 != 0 {
				a = x
			} else {
				x = a
			}
		}
	}
	return 0
}

func (s *seccomp) mode() int {
	switch {
	case s == nil:
		return 0
	case s.strict:
		return seccompModeStrict
	}
	return seccompModeFilter
}

func (s *seccomp) filters() (n int) {
	for ; s != nil && !s.strict; s = s.prev {
		n++
	}
	return n
}

// decide returns what the filters want done with a system call: the action
// of the one that wants the most.
func (s *seccomp) decide(nr, pc uint64, args [6]uint64) uint32 {
	var d [seccompDataLen]byte
	le := binary.LittleEndian
	le.PutUint32(d[0:], uint32(nr))
	le.PutUint32(d[4:], auditArch)
	le.PutUint64(d[8:], pc)
	for i, a := range args {
		le.PutUint64(d[16+8*i:], a)
	}
	ret := uint32(secRetAllow)
	for ; s != nil; s = s.prev {
		if r := runBPF(s.prog, &d); int32(r&secRetAction) < int32(ret&secRetAction) {
			ret = r
		}
	}
	return ret
}

// checkSeccomp decides about a system call of a restricted thread. If ok is
// false, it must not run and returns ret.
func (t *Thread) checkSeccomp(s *seccomp, nr uint64, args [6]uint64) (ret uint64, ok bool) {
	if s.strict {
		switch nr {
		case SYS_READ, SYS_WRITE, SYS_EXIT, SYS_RT_SIGRETURN:
			return 0, true
		}
		t.P.exitGroup(SIGKILL, true)
		t.exitThread(0)
		return 0, false
	}
	return t.filterSeccomp(s, nr, args, false)
}

// filterSeccomp applies the filters; traced is set once the tracer has
// decided.
func (t *Thread) filterSeccomp(s *seccomp, nr uint64, args [6]uint64, traced bool) (ret uint64, ok bool) {
	pc := t.exc.PC + syscallLen
	r := s.decide(nr, pc, args)
	switch r & secRetAction {
	case secRetAllow:
		return 0, true
	case secRetLog:
		return 0, true
	case secRetErrno:
		return uint64(-int64(min(r&secRetData, 4095))), false
	case secRetUserNotif:
		// Nothing can listen for it (SECCOMP_FILTER_FLAG_NEW_LISTENER is
		// refused), and Linux fails the call then.
		return errno(ENOSYS), false
	case secRetTrace:
		if traced {
			return 0, true
		}
		if ret, ok := t.traceSeccomp(uint16(r & secRetData)); !ok {
			return ret, false
		}
		// The tracer may have made it another call.
		return t.filterSeccomp(s, t.exc.Nr, t.exc.Args, true)
	case secRetTrap:
		// The handler finds the registers as they were and decides what the
		// call returns.
		si := SigInfo{Signo: SIGSYS, Errno: int32(r & secRetData), Code: 1} // SYS_SECCOMP
		si.Raw = make([]byte, 128)
		binary.LittleEndian.PutUint64(si.Raw[16:], pc)
		binary.LittleEndian.PutUint32(si.Raw[24:], uint32(nr))
		binary.LittleEndian.PutUint32(si.Raw[28:], auditArch)
		var regs vm.Regs
		if err := t.vcpu.GetRegs(&regs); err != nil {
			return errno(EIO), false
		}
		regs.FinishSyscall(&t.exc)
		regs.SetRet(syscallRollback(nr, args))
		if err := t.vcpu.SetRegs(&regs); err != nil {
			return errno(EIO), false
		}
		t.regsSet = true
		t.forceSignal(si)
		return 0, false
	}
	if tr := t.P.k.Trace; tr != nil {
		fmt.Fprintf(tr, "[%d] seccomp: %s is not allowed (%#x)\n", t.TID, sysName(nr), r)
	}
	t.P.mu.Lock()
	others := len(t.P.threads) > 1
	t.P.mu.Unlock()
	if r&secRetAction != secRetKillThread || !others {
		t.P.exitGroup(SIGSYS, true)
	}
	t.exitThread(0)
	return 0, false
}

func (t *Thread) sysSeccomp(op, flags int, arg uint64) uint64 {
	const (
		setStrict, setFilter, actionAvail = 0, 1, 2

		flagTSync, flagLog, flagSpecAllow, flagTSyncESRCH = 1, 2, 4, 16
	)
	switch op {
	case setStrict:
		if flags != 0 || arg != 0 {
			return errno(EINVAL)
		}
		return t.setSeccompStrict()
	case actionAvail:
		var b [4]byte
		if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
			return errno(EFAULT)
		}
		switch binary.LittleEndian.Uint32(b[:]) {
		case secRetKillProcess, secRetKillThread, secRetTrap, secRetErrno, secRetTrace, secRetLog, secRetAllow:
			return 0
		}
		return errno(EOPNOTSUPP)
	case setFilter:
	default:
		return errno(EINVAL)
	}
	if flags&^(flagTSync|flagLog|flagSpecAllow|flagTSyncESRCH) != 0 {
		t.P.k.Unsupported("seccomp flags " + itoa(flags)) // a listener for SECCOMP_RET_USER_NOTIF
		return errno(EINVAL)
	}
	c := t.P.creds()
	if !c.noNewPrivs && !c.effective.has(capSysAdmin) {
		return errno(EACCES)
	}
	var fp [16]byte // struct sock_fprog
	if err := t.P.MM.CopyIn(arg, fp[:]); err != nil {
		return errno(EFAULT)
	}
	n := int(binary.LittleEndian.Uint16(fp[:]))
	if n == 0 || n > 4096 {
		return errno(EINVAL)
	}
	raw := make([]byte, 8*n)
	if err := t.P.MM.CopyIn(binary.LittleEndian.Uint64(fp[8:]), raw); err != nil {
		return errno(EFAULT)
	}
	f := &seccomp{prog: make([]bpfInsn, n), prev: t.seccomp.Load()}
	for i := range f.prog {
		b := raw[8*i:]
		f.prog[i] = bpfInsn{binary.LittleEndian.Uint16(b), b[2], b[3], binary.LittleEndian.Uint32(b[4:])}
	}
	if !checkBPF(f.prog) || f.prev != nil && f.prev.strict {
		return errno(EINVAL)
	}
	if flags&flagTSync == 0 {
		t.seccomp.Store(f)
		return 0
	}
	// All threads of the process get the filters of this one. That must not
	// take any away from them.
	t.P.mu.Lock()
	defer t.P.mu.Unlock()
	for _, o := range t.P.threads {
		if o != t && !f.includes(o.seccomp.Load()) {
			if flags&flagTSyncESRCH != 0 {
				return errno(ESRCH)
			}
			return uint64(o.TID)
		}
	}
	for _, o := range t.P.threads {
		o.seccomp.Store(f)
		if o != t {
			o.interrupt() // out of the fast path of system calls
		}
	}
	return 0
}

func (s *seccomp) includes(o *seccomp) bool {
	if o == nil {
		return true
	}
	for ; s != nil; s = s.prev {
		if s == o {
			return true
		}
	}
	return false
}

func (t *Thread) setSeccompStrict() uint64 {
	if s := t.seccomp.Load(); s != nil {
		if s.strict {
			return 0
		}
		return errno(EINVAL)
	}
	t.seccomp.Store(&seccomp{strict: true})
	return 0
}
