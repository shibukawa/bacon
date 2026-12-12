//go:build windows && arm64

package kernel

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vm"
	"github.com/shibukawa/tct/internal/whp"
)

type vmReg = whp.Reg

func vmXn(n int) whp.Reg { return whp.Xn(n) }

const (
	SA_NOCLDSTOP = 0x00000001
	SA_NOCLDWAIT = 0x00000002
	SA_SIGINFO   = 0x00000004
	SA_RESTORER  = 0x04000000
	SA_ONSTACK   = 0x08000000
	SA_RESTART   = 0x10000000
	SA_NODEFER   = 0x40000000
	SA_RESETHAND = 0x80000000

	sigDfl = 0
	sigIgn = 1

	SS_ONSTACK = 1
	SS_DISABLE = 2

	SigtrampVA = 0x0000_FFFF_FFFF_8000
)

type SigAction struct {
	Handler  uint64
	Flags    uint64
	Restorer uint64
	Mask     uint64
}

type SigHand struct {
	mu  sync.Mutex
	act [NSIG]SigAction
}

func newSigHand() *SigHand { return &SigHand{} }

func (s *SigHand) clone() *SigHand {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &SigHand{act: s.act}
}

// SigInfo is a subset of siginfo_t.
type SigInfo struct {
	Signo   int
	Errno   int32
	Code    int32
	PID     int32
	UID     uint32
	Status  int32
	Addr    uint64
	Value   uint64
	TimerID int32
	Overrun int32
	FD      int32
	Band    int64
	Raw     []byte // from rt_sigqueueinfo
}

const (
	SI_USER   = 0
	SI_QUEUE  = -1
	SI_TIMER  = -2
	SI_TKILL  = -6
	SI_KERNEL = 0x80
)

func (si *SigInfo) bytes() []byte {
	b := make([]byte, 128)
	if si.Raw != nil {
		copy(b, si.Raw)
	}
	binary.LittleEndian.PutUint32(b[0:], uint32(si.Signo))
	binary.LittleEndian.PutUint32(b[4:], uint32(si.Errno))
	binary.LittleEndian.PutUint32(b[8:], uint32(si.Code))
	if si.Raw != nil {
		return b
	}
	switch si.Signo {
	case SIGSEGV, SIGBUS, SIGILL, SIGFPE, SIGTRAP:
		binary.LittleEndian.PutUint64(b[16:], si.Addr)
	case SIGCHLD:
		binary.LittleEndian.PutUint32(b[16:], uint32(si.PID))
		binary.LittleEndian.PutUint32(b[20:], si.UID)
		binary.LittleEndian.PutUint32(b[24:], uint32(si.Status))
	default:
		if si.Code == SI_TIMER {
			binary.LittleEndian.PutUint32(b[16:], uint32(si.TimerID))
			binary.LittleEndian.PutUint32(b[20:], uint32(si.Overrun))
			binary.LittleEndian.PutUint64(b[24:], si.Value)
		} else {
			binary.LittleEndian.PutUint32(b[16:], uint32(si.PID))
			binary.LittleEndian.PutUint32(b[20:], si.UID)
			binary.LittleEndian.PutUint64(b[24:], si.Value)
		}
	}
	return b
}

func sigBit(sig int) uint64 { return 1 << (sig - 1) }

const unblockable = 1<<(SIGKILL-1) | 1<<(SIGSTOP-1)

func defaultIgnored(sig int) bool {
	switch sig {
	case SIGCHLD, SIGURG, SIGWINCH, SIGCONT:
		return true
	}
	return false
}

func (t *Thread) signalPending() bool {
	blocked := t.sigmask.Load() &^ unblockable
	return (t.pending.pending()|t.P.sharedPending.pending())&^blocked != 0
}

// signal sends a process-directed signal.
func (p *Process) signal(si SigInfo) {
	if si.Signo == 0 {
		return
	}
	p.Sig.mu.Lock()
	act := p.Sig.act[si.Signo-1]
	p.Sig.mu.Unlock()
	if si.Signo == SIGKILL {
		p.exitGroup(SIGKILL, true)
		return
	}
	// Find a thread that doesn't block it.
	p.mu.Lock()
	var target *Thread
	for _, t := range p.threads {
		if t.sigmask.Load()&sigBit(si.Signo) == 0 {
			target = t
			break
		}
	}
	all := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		all = append(all, t)
	}
	p.mu.Unlock()
	// Ignored signals are discarded only if not blocked: a blocked one stays
	// pending (sigwait/signalfd consumers rely on that).
	ignored := act.Handler == sigIgn || (act.Handler == sigDfl && defaultIgnored(si.Signo))
	if ignored && (target != nil || len(all) == 0) {
		return
	}
	p.sharedPending.push(si)
	if target != nil {
		target.interrupt()
		return
	}
	// All block it: still wake sigtimedwait/signalfd waiters.
	for _, t := range all {
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
}

// signalThread sends a thread-directed signal.
func (t *Thread) signalThread(si SigInfo) {
	if si.Signo == SIGKILL {
		t.P.exitGroup(SIGKILL, true)
		return
	}
	p := t.P
	p.Sig.mu.Lock()
	act := p.Sig.act[si.Signo-1]
	p.Sig.mu.Unlock()
	ignored := act.Handler == sigIgn || (act.Handler == sigDfl && defaultIgnored(si.Signo))
	if ignored && t.sigmask.Load()&sigBit(si.Signo) == 0 {
		return
	}
	t.pending.push(si)
	t.interrupt()
}

// forceSignal delivers a synchronous fault signal; if blocked or ignored the
// default action (kill) applies.
func (t *Thread) forceSignal(si SigInfo) {
	p := t.P
	p.Sig.mu.Lock()
	act := &p.Sig.act[si.Signo-1]
	if t.sigmask.Load()&sigBit(si.Signo) != 0 || act.Handler == sigIgn {
		act.Handler = sigDfl
		t.sigmask.Store(t.sigmask.Load() &^ sigBit(si.Signo))
	}
	p.Sig.mu.Unlock()
	t.pending.push(si)
}

// deliverSignals handles pending signals before returning to user mode.
// Returns true if the thread must re-evaluate (e.g. killed).
func (t *Thread) deliverSignals() bool {
	restart := t.restartCode
	t.restartCode = 0
	for {
		blocked := t.sigmask.Load() &^ unblockable
		si, ok := t.pending.pop(blocked)
		if !ok {
			si, ok = t.P.sharedPending.pop(blocked)
		}
		if !ok {
			if restart != 0 {
				t.restartSyscall()
			}
			return false
		}
		p := t.P
		p.Sig.mu.Lock()
		act := p.Sig.act[si.Signo-1]
		if act.Handler > sigIgn && act.Flags&SA_RESETHAND != 0 {
			p.Sig.act[si.Signo-1] = SigAction{}
		}
		p.Sig.mu.Unlock()
		switch {
		case act.Handler == sigIgn:
			continue
		case act.Handler == sigDfl:
			switch si.Signo {
			case SIGCHLD, SIGURG, SIGWINCH, SIGCONT:
				continue
			case SIGSTOP, SIGTSTP, SIGTTIN, SIGTTOU:
				// Job control stop is not implemented yet: ignore.
				p.k.Unsupported("job control stop")
				continue
			}
			p.exitGroup(si.Signo, true)
			t.exitThread(0)
			return true
		}
		if restart != 0 {
			if act.Flags&SA_RESTART != 0 || restart == errno(ERESTARTNOINTR) {
				t.restartSyscall()
			} else {
				t.vcpu.Set([]whp.Reg{whp.X0}, []uint64{errno(EINTR)})
			}
			restart = 0
		}
		if tr := p.k.Trace; tr != nil {
			fmt.Fprintf(tr, "[%d] --- signal %d code=%d addr=%#x handler=%#x pc=%#x\n", t.TID, si.Signo, si.Code, si.Addr, act.Handler, t.exc.ELR)
		}
		if err := t.setupFrame(si, act); err != nil {
			p.exitGroup(SIGSEGV, true)
			t.exitThread(0)
			return true
		}
		return false
	}
}

// restartSyscall rewinds PC to the svc and restores the original X0.
func (t *Thread) restartSyscall() {
	pc := t.exc.ELR - 4
	t.vcpu.Set([]whp.Reg{whp.X0, whp.Pc, whp.ElrEl1}, []uint64{t.exc.X[0], pc, pc})
	t.exc.ELR = pc
}

// Signal frame layout (arm64 struct rt_sigframe).
const (
	frameInfo   = 0
	frameUC     = 128
	ucStack     = frameUC + 16
	ucSigmask   = frameUC + 40
	ucMcontext  = frameUC + 176
	mcFault     = ucMcontext
	mcRegs      = ucMcontext + 8
	mcSP        = ucMcontext + 256
	mcPC        = ucMcontext + 264
	mcPstate    = ucMcontext + 272
	mcReserved  = ucMcontext + 288
	frameSize   = mcReserved + 4096
	fpsimdMagic = 0x46508001
	fpsimdSize  = 528
)

func (t *Thread) setupFrame(si SigInfo, act SigAction) error {
	var r vm.Regs
	if err := t.vcpu.GetRegs(&r); err != nil {
		return err
	}
	sp := r.SP
	onStack := t.altSize != 0 && sp > t.altSP && sp <= t.altSP+t.altSize
	if act.Flags&SA_ONSTACK != 0 && t.altSize != 0 && t.altFlags&SS_DISABLE == 0 && !onStack {
		sp = t.altSP + t.altSize
	}
	sp = (sp - 16) &^ 15 // frame record
	record := sp
	sp = (sp - frameSize) &^ 15
	frame := make([]byte, frameSize)
	copy(frame[frameInfo:], si.bytes())
	le := binary.LittleEndian
	le.PutUint64(frame[ucStack:], t.altSP)
	flags := uint32(0)
	if t.altSize == 0 || t.altFlags&SS_DISABLE != 0 {
		flags = SS_DISABLE
	} else if onStack {
		flags = SS_ONSTACK
	}
	le.PutUint32(frame[ucStack+8:], flags)
	le.PutUint64(frame[ucStack+16:], t.altSize)
	oldMask := t.sigmask.Load()
	if t.hasSaved {
		oldMask = t.savedMask
		t.hasSaved = false
	}
	le.PutUint64(frame[ucSigmask:], oldMask)
	le.PutUint64(frame[mcFault:], si.Addr)
	for i := 0; i < 31; i++ {
		le.PutUint64(frame[mcRegs+8*i:], r.X[i])
	}
	le.PutUint64(frame[mcSP:], r.SP)
	le.PutUint64(frame[mcPC:], r.PC)
	le.PutUint64(frame[mcPstate:], r.PSTATE)
	fp := frame[mcReserved:]
	le.PutUint32(fp[0:], fpsimdMagic)
	le.PutUint32(fp[4:], fpsimdSize)
	le.PutUint32(fp[8:], uint32(r.FPSR))
	le.PutUint32(fp[12:], uint32(r.FPCR))
	for i := 0; i < 32; i++ {
		le.PutUint64(fp[16+16*i:], r.V[i][0])
		le.PutUint64(fp[16+16*i+8:], r.V[i][1])
	}
	// Terminator (zero) follows at fpsimdSize; frame is zeroed already.
	var rec [16]byte
	le.PutUint64(rec[0:], r.X[29])
	le.PutUint64(rec[8:], r.X[30])
	as := t.P.MM
	if err := as.CopyOut(sp, frame); err != nil {
		return err
	}
	if err := as.CopyOut(record, rec[:]); err != nil {
		return err
	}
	restorer := uint64(SigtrampVA)
	if act.Flags&SA_RESTORER != 0 && act.Restorer != 0 {
		restorer = act.Restorer
	}
	r.X[0] = uint64(si.Signo)
	r.X[1] = sp + frameInfo
	r.X[2] = sp + frameUC
	r.X[29] = record
	r.X[30] = restorer
	r.SP = sp
	r.PC = act.Handler
	r.PSTATE &^= 1 << 21 // clear SS
	newMask := oldMask | act.Mask
	if act.Flags&SA_NODEFER == 0 {
		newMask |= sigBit(si.Signo)
	}
	t.sigmask.Store(newMask &^ unblockable)
	if err := t.vcpu.SetRegs(&r); err != nil {
		return err
	}
	t.exc.ELR, t.exc.SPSR = r.PC, r.PSTATE
	return nil
}

func (t *Thread) sysRtSigreturn() uint64 {
	var sp [1]uint64
	t.vcpu.Get([]whp.Reg{whp.SpEl0}, sp[:])
	frame := make([]byte, frameSize)
	if err := t.P.MM.CopyIn(sp[0], frame); err != nil {
		t.forceSignal(SigInfo{Signo: SIGSEGV, Code: SI_KERNEL})
		return 0
	}
	le := binary.LittleEndian
	var r vm.Regs
	for i := 0; i < 31; i++ {
		r.X[i] = le.Uint64(frame[mcRegs+8*i:])
	}
	r.SP = le.Uint64(frame[mcSP:])
	r.PC = le.Uint64(frame[mcPC:])
	r.PSTATE = le.Uint64(frame[mcPstate:]) & 0xF0000000 // NZCV only, EL0t
	var cur vm.Regs
	t.vcpu.GetRegs(&cur)
	r.TPIDR = cur.TPIDR
	fp := frame[mcReserved:]
	if le.Uint32(fp[0:]) == fpsimdMagic {
		r.FPSR = uint64(le.Uint32(fp[8:]))
		r.FPCR = uint64(le.Uint32(fp[12:]))
		for i := 0; i < 32; i++ {
			r.V[i][0] = le.Uint64(fp[16+16*i:])
			r.V[i][1] = le.Uint64(fp[16+16*i+8:])
		}
	} else {
		r.V, r.FPSR, r.FPCR = cur.V, cur.FPSR, cur.FPCR
	}
	t.sigmask.Store(le.Uint64(frame[ucSigmask:]) &^ unblockable)
	ss := le.Uint64(frame[ucStack:])
	sz := le.Uint64(frame[ucStack+16:])
	fl := int(le.Uint32(frame[ucStack+8:]))
	if fl&SS_DISABLE == 0 && sz != 0 {
		t.altSP, t.altSize, t.altFlags = ss, sz, 0
	}
	t.vcpu.SetRegs(&r)
	t.exc.ELR, t.exc.SPSR = r.PC, r.PSTATE
	t.regsSet = true
	return 0
}

// ---- syscalls ----

func (t *Thread) sysRtSigaction(sig int, act, oact, size uint64) uint64 {
	if sig < 1 || sig > NSIG || size != 8 {
		return errno(EINVAL)
	}
	if act != 0 && (sig == SIGKILL || sig == SIGSTOP) {
		return errno(EINVAL)
	}
	p := t.P
	var nb [32]byte
	if act != 0 {
		if err := p.MM.CopyIn(act, nb[:]); err != nil {
			return errno(EFAULT)
		}
	}
	p.Sig.mu.Lock()
	old := p.Sig.act[sig-1]
	if act != 0 {
		le := binary.LittleEndian
		p.Sig.act[sig-1] = SigAction{
			Handler: le.Uint64(nb[0:]), Flags: le.Uint64(nb[8:]),
			Restorer: le.Uint64(nb[16:]), Mask: le.Uint64(nb[24:]) &^ unblockable,
		}
	}
	p.Sig.mu.Unlock()
	if oact != 0 {
		var ob [32]byte
		le := binary.LittleEndian
		le.PutUint64(ob[0:], old.Handler)
		le.PutUint64(ob[8:], old.Flags)
		le.PutUint64(ob[16:], old.Restorer)
		le.PutUint64(ob[24:], old.Mask)
		if err := p.MM.CopyOut(oact, ob[:]); err != nil {
			return errno(EFAULT)
		}
	}
	return 0
}

const (
	SIG_BLOCK   = 0
	SIG_UNBLOCK = 1
	SIG_SETMASK = 2
)

func (t *Thread) sysRtSigprocmask(how int, set, oset, size uint64) uint64 {
	if size != 8 {
		return errno(EINVAL)
	}
	old := t.sigmask.Load()
	if set != 0 {
		var b [8]byte
		if err := t.P.MM.CopyIn(set, b[:]); err != nil {
			return errno(EFAULT)
		}
		m := binary.LittleEndian.Uint64(b[:])
		var n uint64
		switch how {
		case SIG_BLOCK:
			n = old | m
		case SIG_UNBLOCK:
			n = old &^ m
		case SIG_SETMASK:
			n = m
		default:
			return errno(EINVAL)
		}
		t.sigmask.Store(n &^ unblockable)
	}
	if oset != 0 {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], old)
		if err := t.P.MM.CopyOut(oset, b[:]); err != nil {
			return errno(EFAULT)
		}
	}
	return 0
}

func (t *Thread) sysSigaltstack(ss, oss uint64) uint64 {
	var sp [1]uint64
	t.vcpu.Get([]whp.Reg{whp.SpEl0}, sp[:])
	onStack := t.altSize != 0 && sp[0] > t.altSP && sp[0] <= t.altSP+t.altSize
	if oss != 0 {
		var b [24]byte
		le := binary.LittleEndian
		le.PutUint64(b[0:], t.altSP)
		fl := uint32(t.altFlags)
		if t.altSize == 0 {
			fl = SS_DISABLE
		}
		if onStack {
			fl = SS_ONSTACK
		}
		le.PutUint32(b[8:], fl)
		le.PutUint64(b[16:], t.altSize)
		if err := t.P.MM.CopyOut(oss, b[:]); err != nil {
			return errno(EFAULT)
		}
	}
	if ss != 0 {
		if onStack {
			return errno(EPERM)
		}
		var b [24]byte
		if err := t.P.MM.CopyIn(ss, b[:]); err != nil {
			return errno(EFAULT)
		}
		le := binary.LittleEndian
		fl := int(le.Uint32(b[8:]))
		if fl&SS_DISABLE != 0 {
			t.altSP, t.altSize, t.altFlags = 0, 0, SS_DISABLE
		} else {
			if le.Uint64(b[16:]) < 2048 {
				return errno(ENOMEM)
			}
			t.altSP, t.altSize, t.altFlags = le.Uint64(b[0:]), le.Uint64(b[16:]), 0
		}
	}
	return 0
}

func (t *Thread) sysRtSigsuspend(set, size uint64) uint64 {
	var b [8]byte
	if err := t.P.MM.CopyIn(set, b[:]); err != nil {
		return errno(EFAULT)
	}
	t.savedMask = t.sigmask.Load()
	t.hasSaved = true
	t.sigmask.Store(binary.LittleEndian.Uint64(b[:]) &^ unblockable)
	for !t.Interrupted() {
		<-t.wake
	}
	return errno(EINTR) // ERESTARTNOHAND semantics: never restarted
}

func (t *Thread) restoreSavedMask() {
	if t.hasSaved && !t.signalPending() {
		t.sigmask.Store(t.savedMask)
		t.hasSaved = false
	}
}

func (t *Thread) sysRtSigpending(set uint64) uint64 {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], (t.pending.pending()|t.P.sharedPending.pending())&t.sigmask.Load())
	if err := t.P.MM.CopyOut(set, b[:]); err != nil {
		return errno(EFAULT)
	}
	return 0
}

func (t *Thread) sysRtSigtimedwait(set, info, ts uint64) uint64 {
	var b [8]byte
	if err := t.P.MM.CopyIn(set, b[:]); err != nil {
		return errno(EFAULT)
	}
	want := binary.LittleEndian.Uint64(b[:]) &^ unblockable
	timeout, err := t.readTimeout(ts)
	if err != nil {
		return errno(err)
	}
	deadline := deadlineFrom(timeout)
	for {
		si, ok := t.pending.pop(^want)
		if !ok {
			si, ok = t.P.sharedPending.pop(^want)
		}
		if ok {
			if info != 0 {
				t.P.MM.CopyOut(info, si.bytes())
			}
			return uint64(si.Signo)
		}
		if t.kill.Load() {
			return errno(EINTR)
		}
		// Interrupted by a signal outside the set that is unblocked?
		blocked := t.sigmask.Load() &^ want
		if (t.pending.pending()|t.P.sharedPending.pending())&^blocked&^want != 0 {
			return errno(EINTR)
		}
		rem := deadline.remaining()
		if rem == 0 {
			return errno(EAGAIN)
		}
		if err := t.Block(nil, rem); err == ETIMEDOUT {
			return errno(EAGAIN)
		}
	}
}

func (t *Thread) sysKill(pid int, sig int) uint64 {
	if sig < 0 || sig > NSIG {
		return errno(EINVAL)
	}
	k := t.P.k
	si := SigInfo{Signo: sig, Code: SI_USER, PID: int32(t.P.PID), UID: t.P.Creds.UID}
	var targets []*Process
	k.mu.Lock()
	switch {
	case pid > 0:
		if p := k.procs[pid]; p != nil {
			targets = append(targets, p)
		}
	case pid == 0 || pid < -1:
		pg := t.P.PGID
		if pid < -1 {
			pg = -pid
		}
		for _, p := range k.procs {
			if p.PGID == pg {
				targets = append(targets, p)
			}
		}
	case pid == -1:
		for _, p := range k.procs {
			if p != t.P && p.PID != 1 {
				targets = append(targets, p)
			}
		}
	}
	k.mu.Unlock()
	if len(targets) == 0 {
		return errno(ESRCH)
	}
	for _, p := range targets {
		p.mu.Lock()
		z := p.zombie
		p.mu.Unlock()
		if !z && sig != 0 {
			// The container's init ignores signals it has no handler for.
			if p.PID == 1 && p == k.init {
				p.Sig.mu.Lock()
				h := p.Sig.act[sig-1].Handler
				p.Sig.mu.Unlock()
				if h == sigDfl && t.P != p && sig != SIGKILL {
					continue
				}
			}
			p.signal(si)
		}
	}
	return 0
}

func (t *Thread) sysTgkill(tgid, tid, sig int) uint64 {
	if sig < 0 || sig > NSIG {
		return errno(EINVAL)
	}
	target := t.P.k.Thread(tid)
	if target == nil || (tgid > 0 && target.P.PID != tgid) {
		return errno(ESRCH)
	}
	if sig != 0 {
		target.signalThread(SigInfo{Signo: sig, Code: SI_TKILL, PID: int32(t.P.PID), UID: t.P.Creds.UID})
	}
	return 0
}

// Signal delivers a signal from outside the container (docker kill).
// Like Linux for a namespace's init, signals with default disposition are
// ignored by PID 1 unless the signal is SIGKILL.
func (k *Kernel) Signal(pid int, sig int) {
	p := k.Process(pid)
	if p == nil || sig <= 0 || sig > NSIG {
		return
	}
	if sig == SIGKILL {
		p.exitGroup(SIGKILL, true)
		return
	}
	if p == k.init {
		p.Sig.mu.Lock()
		h := p.Sig.act[sig-1].Handler
		p.Sig.mu.Unlock()
		if h == sigDfl {
			return
		}
	}
	p.signal(SigInfo{Signo: sig, Code: SI_USER})
}

var signalNames = map[string]int{
	"HUP": SIGHUP, "INT": SIGINT, "QUIT": SIGQUIT, "ILL": SIGILL, "TRAP": SIGTRAP, "ABRT": SIGABRT,
	"BUS": SIGBUS, "FPE": SIGFPE, "KILL": SIGKILL, "USR1": SIGUSR1, "SEGV": SIGSEGV, "USR2": SIGUSR2,
	"PIPE": SIGPIPE, "ALRM": SIGALRM, "TERM": SIGTERM, "CHLD": SIGCHLD, "CONT": SIGCONT, "STOP": SIGSTOP,
	"TSTP": SIGTSTP, "TTIN": SIGTTIN, "TTOU": SIGTTOU, "URG": SIGURG, "XCPU": SIGXCPU, "XFSZ": SIGXFSZ,
	"VTALRM": SIGVTALRM, "PROF": SIGPROF, "WINCH": SIGWINCH, "IO": SIGIO, "PWR": SIGPWR, "SYS": SIGSYS,
}

// SignalNumber parses "SIGTERM", "TERM" or "15" (0 if empty/unknown).
func SignalNumber(s string) int {
	if s == "" {
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return signalNames[strings.TrimPrefix(strings.ToUpper(s), "SIG")]
}
