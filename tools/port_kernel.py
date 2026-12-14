"""Switch the kernel package to the architecture-neutral vm API."""

def patch(p, pairs):
    s = open(p, encoding='utf-8').read()
    for old, new in pairs:
        assert old in s, (p, old[:80])
        s = s.replace(old, new, 1)
    open(p, 'w', encoding='utf-8').write(s)

k = 'internal/kernel/kernel.go'
s = open(k, encoding='utf-8').read()
start = s.index('// handleException processes one EL0 exception.')
end = s.index('// exitThread terminates the calling thread.')
s = s[:start] + '''// handleException processes one trap. Returns true if the thread is gone.
func (t *Thread) handleException() bool {
	e := &t.exc
	switch e.Kind {
	case vm.TrapSyscall:
		t.regsSet = false
		a := e.Args
		ret := t.syscall(e.Nr, a[0], a[1], a[2], a[3], a[4], a[5])
		if t.exited.Load() {
			return true
		}
		if t.regsSet {
			return false
		}
		if ret == errno(ERESTARTSYS) || ret == errno(ERESTARTNOINTR) {
			// Interrupted: if a handler runs, decide restart in signal delivery.
			t.restartCode = ret
		}
		if err := t.vcpu.ReturnSyscall(e, ret); err != nil {
			t.fatal(err)
			return true
		}
		return false
	case vm.TrapPageFault, vm.TrapSegv:
		r := mm.FaultSegv
		if e.Kind == vm.TrapPageFault {
			r = t.P.MM.HandleFault(e.Addr, e.Write, e.Exec)
		}
		if k := t.P.k; k.Trace != nil && k.TraceFaults {
			fmt.Fprintf(k.Trace, "[%d] fault pc=%#x addr=%#x write=%v exec=%v -> %d (%s)\\n", t.TID, e.PC, e.Addr, e.Write, e.Exec, r, e.Info)
		}
		switch r {
		case mm.FaultHandled:
		case mm.FaultAccess:
			t.forceSignal(SigInfo{Signo: SIGSEGV, Code: 2, Addr: e.Addr})
		case mm.FaultOOM:
			t.forceSignal(SigInfo{Signo: SIGKILL})
		default:
			t.forceSignal(SigInfo{Signo: SIGSEGV, Code: 1, Addr: e.Addr})
		}
		return t.resume()
	case vm.TrapAlignment:
		t.forceSignal(SigInfo{Signo: SIGBUS, Code: 1, Addr: e.Addr})
	case vm.TrapBreakpoint:
		t.forceSignal(SigInfo{Signo: SIGTRAP, Code: 1, Addr: e.Addr})
	case vm.TrapFPE:
		t.forceSignal(SigInfo{Signo: SIGFPE, Addr: e.Addr})
	default:
		if t.P.k.Trace != nil {
			fmt.Fprintf(t.P.k.Trace, "[%d] exception kind=%d pc=%#x %s\\n", t.TID, e.Kind, e.PC, e.Info)
		}
		t.forceSignal(SigInfo{Signo: SIGILL, Code: 1, Addr: e.Addr})
	}
	return t.resume()
}

// resume returns to user mode at the trapping instruction (signal
// delivery, if any, redirects it afterwards).
func (t *Thread) resume() bool {
	if t.exited.Load() {
		return true
	}
	if err := t.vcpu.Resume(&t.exc); err != nil {
		t.fatal(err)
		return true
	}
	return false
}

''' + s[end:]
open(k, 'w', encoding='utf-8').write(s)

patch(k, [
    ('\tcopy(m.Mem.Page(pa), arm64.Words(arm64.MOVZ(8, SYS_RT_SIGRETURN, 0), arm64.SVC(0)))',
     '\tcopy(m.Mem.Page(pa), sigtrampCode())'),
    ('\texc     vm.Exception\n', '\texc     vm.Trap\n'),
    ('fmt.Fprintf(os.Stderr, "thread %d got vcpu %d pc=%#x sp=%#x\\n", t.TID, v.Index, t.start.PC, t.start.SP)',
     'fmt.Fprintf(os.Stderr, "thread %d got vcpu %d pc=%#x sp=%#x\\n", t.TID, v.Index, t.start.Pc(), t.start.Sp())'),
    ('if err := v.SetTTBR0(as.TTBR0()); err != nil {', 'if err := v.SetRoot(as.TTBR0()); err != nil {'),
    ('''				vals := make([]uint64, 5)
				v.Get([]whp.Reg{whp.Pc, whp.Pstate, whp.ElrEl1, whp.EsrEl1, whp.SpEl0}, vals)
				fmt.Fprintf(os.Stderr, "thread %d canceled: pc=%#x pstate=%#x elr=%#x esr=%#x sp0=%#x"+NL, t.TID, vals[0], vals[1], vals[2], vals[3], vals[4])''',
     '''				fmt.Fprintf(os.Stderr, "thread %d canceled: %s"+NL, t.TID, v.DebugState())'''),
    ('\t"github.com/shibukawa/bacon/internal/arm64"\n', ''),
    ('\t"github.com/shibukawa/bacon/internal/whp"\n', ''),
])

sg = 'internal/kernel/signal.go'
s = open(sg, encoding='utf-8').read()
# Move the arm64 frame code into sigframe_arm64.go.
fs = s.index('// Signal frame layout (arm64 struct rt_sigframe).')
fe = s.index('// ---- syscalls ----')
frame = s[fs:fe]
s = s[:fs] + s[fe:]
s = s.replace('''type vmReg = whp.Reg

func vmXn(n int) whp.Reg { return whp.Xn(n) }

''', '')
s = s.replace('\t"github.com/shibukawa/bacon/internal/whp"\n', '')
s = s.replace('\t"github.com/shibukawa/bacon/internal/vm"\n', '')
s = s.replace('''				t.vcpu.Set([]whp.Reg{whp.X0}, []uint64{errno(EINTR)})''',
              '''				t.vcpu.SetSyscallRet(errno(EINTR))''')
s = s.replace('''// restartSyscall rewinds PC to the svc and restores the original X0.
func (t *Thread) restartSyscall() {
	pc := t.exc.ELR - 4
	t.vcpu.Set([]whp.Reg{whp.X0, whp.Pc, whp.ElrEl1}, []uint64{t.exc.X[0], pc, pc})
	t.exc.ELR = pc
}''', '''// restartSyscall makes the interrupted system call run again.
func (t *Thread) restartSyscall() {
	t.vcpu.RestartSyscall(&t.exc)
}''')
s = s.replace('''	var sp [1]uint64
	t.vcpu.Get([]whp.Reg{whp.SpEl0}, sp[:])
	onStack := t.altSize != 0 && sp[0] > t.altSP && sp[0] <= t.altSP+t.altSize''',
              '''	usp, _ := t.vcpu.UserSP()
	onStack := t.altSize != 0 && usp > t.altSP && usp <= t.altSP+t.altSize''')
s = s.replace('''pc=%#x\\n", t.TID, si.Signo, si.Code, si.Addr, act.Handler, t.exc.ELR)''',
              '''pc=%#x\\n", t.TID, si.Signo, si.Code, si.Addr, act.Handler, t.exc.PC)''')
s = s.replace('''
	SigtrampVA = 0x0000_FFFF_FFFF_8000
''', '\n')
open(sg, 'w', encoding='utf-8').write(s)

frame = frame.replace('''	t.exc.ELR, t.exc.SPSR = r.PC, r.PSTATE
	return nil''', '''	return nil''')
frame = frame.replace('''	var sp [1]uint64
	t.vcpu.Get([]whp.Reg{whp.SpEl0}, sp[:])
	frame := make([]byte, frameSize)
	if err := t.P.MM.CopyIn(sp[0], frame); err != nil {''', '''	usp, _ := t.vcpu.UserSP()
	frame := make([]byte, frameSize)
	if err := t.P.MM.CopyIn(usp, frame); err != nil {''')
frame = frame.replace('''	t.vcpu.SetRegs(&r)
	t.exc.ELR, t.exc.SPSR = r.PC, r.PSTATE
	t.regsSet = true''', '''	t.vcpu.SetRegs(&r)
	t.regsSet = true''')
open('internal/kernel/sigframe_arm64.go', 'w', encoding='utf-8').write('''//go:build windows && arm64

package kernel

import (
	"encoding/binary"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/vm"
)

// SigtrampVA is where the shared rt_sigreturn trampoline is mapped.
const SigtrampVA = 0x0000_FFFF_FFFF_8000

// sigtrampCode is "mov x8, #__NR_rt_sigreturn; svc #0".
func sigtrampCode() []byte {
	return arm64.Words(arm64.MOVZ(8, SYS_RT_SIGRETURN, 0), arm64.SVC(0))
}

''' + frame)

pr = 'internal/kernel/proc.go'
s = open(pr, encoding='utf-8').read()
s = s.replace('''	r := vm.Regs{SP: sp, PC: img.Entry}
	if t.vcpu == nil {
		t.start = r
	} else {
		if err := t.vcpu.SetRegs(&r); err != nil {
			return EIO
		}
		t.exc.ELR, t.exc.SPSR = r.PC, 0
		t.regsSet = true
	}''', '''	r := vm.NewUserRegs(img.Entry, sp)
	if t.vcpu == nil {
		t.start = r
	} else {
		if err := t.vcpu.SetRegs(&r); err != nil {
			return EIO
		}
		t.regsSet = true
	}''')
s = s.replace('''	regs.X[0] = 0
	if a.stack != 0 {
		regs.SP = a.stack
	}
	if a.flags&CLONE_SETTLS != 0 {
		regs.TPIDR = a.tls
	}''', '''	regs.SetRet(0)
	if a.stack != 0 {
		regs.SetSp(a.stack)
	}
	if a.flags&CLONE_SETTLS != 0 {
		regs.SetTLS(a.tls)
	}''')
s = s.replace('\nvar _ = whp.X0\n', '\n')
s = s.replace('\t"github.com/shibukawa/bacon/internal/whp"\n', '')
# HWCAP block is arm64-specific.
hs = s.index('// HWCAP bits advertised to the guest')
he = s.index('type inodeReader struct')
hw = s[hs:he]
s = s[:hs] + s[he:]
s = s.replace('HWCap: defaultHWCap,', 'HWCap: defaultHWCap, Platform: elfPlatform,')
open(pr, 'w', encoding='utf-8').write(s)

open('internal/kernel/arch_arm64.go', 'w', encoding='utf-8').write('''//go:build windows && arm64

package kernel

const (
	unameMachine = "aarch64"
	elfPlatform  = "aarch64"
)

''' + hw)
print('ok')
