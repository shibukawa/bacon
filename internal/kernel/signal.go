package kernel

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
)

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
	Sync    bool   // raised by the trap in Thread.exc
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

// syncSignals are those that the program itself raises.
const syncSignals = 1<<(SIGSEGV-1) | 1<<(SIGBUS-1) | 1<<(SIGILL-1) | 1<<(SIGTRAP-1) | 1<<(SIGFPE-1) | 1<<(SIGSYS-1)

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
func (p *Process) signal(si SigInfo) { p.signalTo(si, nil) }

// signalTo is signal, and wakes target, which must not block the signal, if
// there is one. Which thread takes it is open until then.
func (p *Process) signalTo(si SigInfo, target *Thread) {
	if si.Signo <= 0 || si.Signo > 64 { // such as an exit signal of clone above 64: Linux sends none
		return
	}
	if p.initFor != nil {
		p = p.initFor
	}
	if si.Signo == SIGKILL {
		p.exitGroup(SIGKILL, true)
		return
	}
	p.jobControlOnSend(si.Signo)
	p.Sig.mu.Lock()
	act := p.Sig.act[si.Signo-1]
	p.Sig.mu.Unlock()
	// Find a thread that doesn't block it, the first one if possible.
	p.mu.Lock()
	if t := p.threads[p.PID]; target == nil && t != nil && t.sigmask.Load()&sigBit(si.Signo) == 0 && t.pending.pending() == 0 {
		target = t
	}
	for _, t := range p.threads {
		if target == nil && t.sigmask.Load()&sigBit(si.Signo) == 0 {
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
	if ignored && (target != nil || len(all) == 0) && (target == nil || target.trace.Load() == nil) {
		return
	}
	p.sharedPending.push(si)
	p.sigQ.Notify()
	if target != nil {
		target.interrupt()
		return
	}
	// All block it, as far as we know: the threads that run may have
	// changed their masks in the guest (vm.Fast), and must look. This
	// also wakes sigtimedwait/signalfd waiters.
	for _, t := range all {
		t.interrupt()
	}
}

// signalThread sends a thread-directed signal.
func (t *Thread) signalThread(si SigInfo) {
	if si.Signo == SIGKILL {
		t.P.exitGroup(SIGKILL, true)
		return
	}
	p := t.P
	p.jobControlOnSend(si.Signo)
	p.Sig.mu.Lock()
	act := p.Sig.act[si.Signo-1]
	p.Sig.mu.Unlock()
	ignored := act.Handler == sigIgn || (act.Handler == sigDfl && defaultIgnored(si.Signo))
	if ignored && t.sigmask.Load()&sigBit(si.Signo) == 0 && t.trace.Load() == nil {
		return
	}
	t.pending.push(si)
	p.sigQ.Notify()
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
		if tr := t.trace.Load(); tr != nil && t.traceTrap(tr, &restart) {
			continue
		}
		if t.kill.Load() {
			return true
		}
		if t.mustStop() {
			if t.waitWhileStopped(restart) {
				return true
			}
			continue
		}
		blocked := t.sigmask.Load() &^ unblockable
		si, ok := t.pending.pop(blocked)
		if !ok {
			si, ok = t.P.sharedPending.pop(blocked)
		}
		if !ok {
			if t.hasSaved {
				// No handler ran that would have put the mask back.
				t.sigmask.Store(t.savedMask)
				t.hasSaved = false
				continue
			}
			if restart != 0 {
				t.restartSyscall()
				t.resumed = true
			}
			return false
		}
		p := t.P
		if tr := t.trace.Load(); tr != nil && si.Signo != SIGKILL {
			if si, ok = t.traceSignal(tr, si, &restart); !ok {
				continue
			}
		}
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
				p.groupStop(si.Signo)
				continue
			}
			t.traceExit(si.Signo, false)
			p.exitGroup(si.Signo, true)
			t.exitThread(0)
			return true
		}
		if restart != 0 {
			if act.Flags&SA_RESTART != 0 && restart == errno(ERESTARTSYS) || restart == errno(ERESTARTNOINTR) {
				t.restartSyscall()
			} else {
				t.vcpu.SetSyscallRet(errno(EINTR))
			}
			restart = 0
		}
		if tr := p.k.Trace; tr != nil {
			fmt.Fprintf(tr, "[%d] --- signal %d code=%d addr=%#x handler=%#x pc=%#x\n", t.TID, si.Signo, si.Code, si.Addr, act.Handler, t.exc.PC)
		}
		if err := t.setupFrame(si, act); err != nil {
			p.exitGroup(SIGSEGV, true)
			t.exitThread(0)
			return true
		}
		if t.stepping() {
			// The first instruction of the handler is the next step.
			t.stepTrap()
			continue
		}
		return false
	}
}

// restartSyscall makes the interrupted system call run again.
func (t *Thread) restartSyscall() {
	t.vcpu.RestartSyscall(&t.exc)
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
	usp, _ := t.vcpu.UserSP()
	onStack := t.altSize != 0 && usp > t.altSP && usp <= t.altSP+t.altSize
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
		t.Block(nil, -1)
	}
	return errno(ERESTARTNOHAND)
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
	deadline := t.waitUntil(timeout)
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
		} else if err == EINTR && t.trace.Load() != nil && t.mustStop() {
			return errno(ERESTARTNOHAND)
		}
	}
}

// mayKill reports whether t may send sig to p.
func (t *Thread) mayKill(p *Process, sig int) bool {
	if p == t.P || sig == SIGCONT && p.SID == t.P.SID {
		return true
	}
	c, o := t.P.creds(), p.creds()
	return c.mayKill(&o)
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
	// A group counts as signalled when one of its members was.
	denied := 0
	for _, p := range targets {
		if !t.mayKill(p, sig) {
			denied++
			continue
		}
		t.killProcess(p, si)
	}
	if denied == len(targets) && pid != -1 {
		return errno(EPERM)
	}
	return 0
}

// killProcess sends a signal that t may send to p.
func (t *Thread) killProcess(p *Process, si SigInfo) {
	p.mu.Lock()
	z := p.zombie
	p.mu.Unlock()
	if z || si.Signo == 0 {
		return
	}
	// The container's init ignores signals it has no handler for.
	if p.PID == 1 && p == p.k.init {
		p.Sig.mu.Lock()
		h := p.Sig.act[si.Signo-1].Handler
		p.Sig.mu.Unlock()
		if h == sigDfl && t.P != p && si.Signo != SIGKILL {
			return
		}
	}
	p.signal(si)
}

func (t *Thread) sysTgkill(tgid, tid, sig int) uint64 {
	if sig < 0 || sig > NSIG {
		return errno(EINVAL)
	}
	target := t.P.k.Thread(tid)
	if target == nil || (tgid > 0 && target.P.PID != tgid) {
		return errno(ESRCH)
	}
	if !t.mayKill(target.P, sig) {
		return errno(EPERM)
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
	if p.initFor != nil {
		p = p.initFor
	}
	if sig == SIGKILL {
		p.exitGroup(SIGKILL, true)
		k.endPause()
		return
	}
	if p == k.init {
		p.Sig.mu.Lock()
		h := p.Sig.act[sig-1].Handler
		p.Sig.mu.Unlock()
		if h == sigDfl && !p.blocksSignal(sig) {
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

// blocksSignal reports whether the main thread blocks sig. Such a signal stays
// pending, also for init, which does not get others without a handler: tini
// takes its signals with sigtimedwait.
func (p *Process) blocksSignal(sig int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.threads[p.PID]
	return t != nil && t.sigmask.Load()&sigBit(sig) != 0
}
