package kernel

import (
	"encoding/binary"
	"sync/atomic"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vm"
)

// ptrace: debuggers and strace. A thread traces others. A traced thread stops
// at what its tracer wants to know of, leaves its registers in its tracee and
// waits; only then the tracer may look at it and change it, and lets it go on.

const (
	ptraceTraceMe    = 0
	ptracePeekText   = 1
	ptracePeekData   = 2
	ptracePokeText   = 4
	ptracePokeData   = 5
	ptraceCont       = 7
	ptraceKill       = 8
	ptraceSingleStep = 9
	ptraceAttach     = 16
	ptraceDetach     = 17
	ptraceSyscall    = 24
	ptraceSysEmu     = 31
	ptraceSysEmuStep = 32

	ptraceSetOptions     = 0x4200
	ptraceGetEventMsg    = 0x4201
	ptraceGetSigInfo     = 0x4202
	ptraceSetSigInfo     = 0x4203
	ptraceGetRegSet      = 0x4204
	ptraceSetRegSet      = 0x4205
	ptraceSeize          = 0x4206
	ptraceInterrupt      = 0x4207
	ptraceListen         = 0x4208
	ptracePeekSigInfo    = 0x4209
	ptraceGetSigMask     = 0x420a
	ptraceSetSigMask     = 0x420b
	ptraceGetSyscallInfo = 0x420e

	// Events. The option that asks for one is 1<<event.
	eventFork      = 1
	eventVfork     = 2
	eventClone     = 3
	eventExec      = 4
	eventVforkDone = 5
	eventExit      = 6
	eventSeccomp   = 7
	eventStop      = 128

	optSysGood  = 1
	optExitKill = 1 << 20
	optMask     = 0xFF | optExitKill

	trapTraceCode = 2 // TRAP_TRACE

	// Register sets (the types of notes in a core file).
	ntPrstatus   = 1
	ntPrfpreg    = 2
	ntXState     = 0x202
	ntARMTLS     = 0x401
	ntARMBreak   = 0x402
	ntARMWatch   = 0x403
	ntARMSyscall = 0x404
)

// Where a traced thread stopped, as PTRACE_GET_SYSCALL_INFO calls it.
const (
	stopOther = iota
	stopEntry
	stopExit
	stopSeccomp
)

// tracee is a traced thread. What is not atomic is under Kernel.traceMu, or
// belongs to the thread while it runs and to its tracer while it is stopped.
type tracee struct {
	t      *Thread
	tid    int
	by     *Thread // nil: not traced any more
	seized bool
	opts   uint64

	trap      atomic.Bool   // the thread is to stop: PTRACE_INTERRUPT and the like
	groupSeen atomic.Uint64 // the last stop of the process that was reported (Process.stopGen)
	listening atomic.Bool   // PTRACE_LISTEN: stopped with its process until something happens
	resume    chan struct{} // closed when the thread may go on

	stopped bool
	gone    bool     // the thread has ended, and status is how
	proc    *Process // of a thread that is gone: the process ended, not only the thread
	group   bool     // stopped with its process
	status  int      // signal | event<<8
	waited  bool     // wait has reported it

	op    int // stopEntry ...
	info  *SigInfo
	msg   uint64
	regs  vm.Regs
	dirty bool  // the tracer has changed regs or call
	call  int64 // system call, or -1
	args  [6]uint64
	data  int // signal to go on with

	// How the thread goes on.
	sys, emu, step bool
}

// traceStop describes a stop.
type traceStop struct {
	status int
	info   *SigInfo
	msg    uint64
	op     int
	call   int64 // -1: not in a system call
	group  bool
	kind   int              // for a checkpoint, see freezePoint
	prep   func(r *vm.Regs) // what the tracer sees instead of the registers
}

// traceStop stops the thread for its tracer. It returns the signal that the
// tracer wants it to go on with, and whether it changed the registers.
func (t *Thread) traceStop(tr *tracee, s traceStop) (sig int, dirty bool) {
	var r vm.Regs
	if err := t.vcpu.GetRegs(&r); err != nil {
		t.fatal(err)
		return 0, false
	}
	if s.prep != nil {
		s.prep(&r)
	}
	if s.info == nil && !s.group {
		s.info = &SigInfo{Signo: s.status & 0x7F, Code: int32(s.status), PID: int32(t.P.PID), UID: t.P.Creds.UID}
	}
	k := t.P.k
	k.traceMu.Lock()
	if tr.by == nil || t.kill.Load() {
		k.traceMu.Unlock()
		return 0, false
	}
	tr.status, tr.info, tr.msg, tr.op, tr.call, tr.group = s.status, s.info, s.msg, s.op, s.call, s.group
	tr.regs, tr.args = r, t.exc.Args
	tr.stopped, tr.waited, tr.dirty, tr.data = true, false, false, 0
	resume := make(chan struct{})
	tr.resume = resume
	by := tr.by.P
	k.traceMu.Unlock()
	tr.notify(by, s.status, s.group)
	t.waitTracer(resume, s.kind)
	k.traceMu.Lock()
	tr.stopped = false // if it was killed
	k.traceMu.Unlock()
	if t.kill.Load() {
		return 0, false
	}
	if tr.dirty {
		if err := t.vcpu.SetRegs(&tr.regs); err != nil {
			t.fatal(err)
		}
	}
	return tr.data, tr.dirty
}

// waitTracer waits for resume, or until the thread is killed.
func (t *Thread) waitTracer(resume <-chan struct{}, kind int) {
	want := t.P.k.M.VPWanted()
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	for !t.kill.Load() {
		select {
		case <-resume:
			t.unpark(nil)
			return
		case <-t.wake:
			if t.P.k.fz.requested() && !t.kill.Load() {
				t.freezePoint(kind, nil)
			}
		case <-want:
			// Lend the idle VP to a runnable thread.
			want = nil
			if err := t.vcpu.Park(); err != nil {
				t.fatal(err)
				return
			}
		}
	}
	t.unpark(nil)
}

// notify tells the tracing process that the thread has stopped or ended.
func (tr *tracee) notify(by *Process, status int, group bool) {
	by.Sig.mu.Lock()
	act := by.Sig.act[SIGCHLD-1]
	by.Sig.mu.Unlock()
	if act.Flags&SA_NOCLDSTOP == 0 {
		code := int32(CLD_TRAPPED)
		if group {
			code = CLD_STOPPED
		}
		by.signal(SigInfo{Signo: SIGCHLD, Code: code, PID: int32(tr.tid), UID: tr.t.P.Creds.UID, Status: int32(status & 0x7F)})
	}
	by.childEv.Notify()
}

// mustStop reports whether the thread may not run on, because its process is
// stopped or its tracer wants to see it.
func (t *Thread) mustStop() bool {
	stopped, tr := t.P.stoppedFlag.Load(), t.trace.Load()
	if tr == nil {
		return stopped
	}
	return tr.trap.Load() || stopped && (tr.listening.Load() || tr.groupSeen.Load() != t.P.stopGen.Load())
}

// traceTrap does the stops that a tracer asked for, and those of the whole
// process. It reports whether there was one. restart is that of
// deliverSignals.
func (t *Thread) traceTrap(tr *tracee, restart *uint64) bool {
	p := t.P
	gen, group := p.stopGen.Load(), p.stoppedFlag.Load()
	trap := tr.trap.Swap(false)
	if !trap && (!group || tr.listening.Load() || tr.groupSeen.Load() == gen) {
		return false
	}
	tr.listening.Store(false)
	s := traceStop{call: -1, kind: freezeUser}
	if group {
		tr.groupSeen.Store(gen)
		s.status, s.group = int(p.stopSig.Load()), true
	} else {
		s.status = SIGTRAP
	}
	if tr.seized {
		s.status |= eventStop << 8
		s.info = &SigInfo{Signo: s.status & 0x7F, Code: int32(s.status), PID: int32(p.PID), UID: p.Creds.UID}
	}
	t.stopForRestart(tr, s, restart)
	return true
}

// stopForRestart is traceStop for a stop after a system call that is to run
// again if *restart is not 0.
func (t *Thread) stopForRestart(tr *tracee, s traceStop, restart *uint64) int {
	if *restart != 0 {
		s.call = int64(t.exc.Nr)
		s.prep = t.showRestart
		if s.kind == freezeUser {
			s.kind = freezeSyscall
		}
	}
	sig, dirty := t.traceStop(tr, s)
	if dirty {
		*restart = t.tracedRestart(tr, *restart)
	}
	return sig
}

// traceSignal shows a signal to the tracer before it is delivered. It returns
// what to deliver instead; ok is false if that is nothing.
func (t *Thread) traceSignal(tr *tracee, si SigInfo, restart *uint64) (_ SigInfo, ok bool) {
	sig := t.stopForRestart(tr, traceStop{status: si.Signo, info: &si, call: -1, kind: freezeUser}, restart)
	if sig <= 0 || sig > NSIG || t.kill.Load() {
		return si, false
	}
	if sig == SIGKILL {
		t.P.exitGroup(SIGKILL, true)
		return si, false
	}
	if sig != si.Signo {
		si = SigInfo{Signo: sig, Code: SI_USER}
		t.P.k.traceMu.Lock()
		if by := tr.by; by != nil {
			si.PID, si.UID = int32(by.P.PID), by.P.Creds.UID
		}
		t.P.k.traceMu.Unlock()
	}
	if t.sigmask.Load()&sigBit(sig) != 0 {
		t.pending.push(si)
		return si, false
	}
	return si, true
}

// traceEvent tells the tracer of an event in the current system call, if it
// wants to know.
func (t *Thread) traceEvent(event int, msg uint64) {
	tr := t.trace.Load()
	if tr == nil || tr.opts&(1<<event) == 0 {
		return
	}
	s := traceStop{status: SIGTRAP | event<<8, msg: msg, call: int64(t.exc.Nr), kind: freezeSyscall, prep: t.showSyscall}
	if t.regsSet { // the call has set the context already
		s.prep, s.kind = nil, freezeUser
	}
	t.traceStop(tr, s)
}

// traceExit is traceEvent for the end of the thread; status is a wait status.
func (t *Thread) traceExit(status int, inCall bool) {
	tr := t.trace.Load()
	if tr == nil || tr.opts&(1<<eventExit) == 0 || t.kill.Load() {
		return
	}
	s := traceStop{status: SIGTRAP | eventExit<<8, msg: uint64(status), call: -1, kind: freezeUser}
	if inCall {
		s.call, s.kind, s.prep = int64(t.exc.Nr), freezeSyscall, t.showSyscall
	}
	t.traceStop(tr, s)
}

func (tr *tracee) syscallStatus() int {
	if tr.opts&optSysGood != 0 {
		return SIGTRAP | 0x80
	}
	return SIGTRAP
}

// traceSend delivers the signal with which a tracer goes on after a stop that
// was not for a signal.
func (t *Thread) traceSend(sig int) {
	if sig > 0 && sig <= NSIG {
		t.signalThread(SigInfo{Signo: sig, Code: SI_USER, PID: int32(t.P.PID)})
	}
}

// traceEnter stops before a system call, if the tracer asked for it. It may
// change the call; run is false if it must not run and returns ret.
func (t *Thread) traceEnter(tr *tracee) (ret uint64, run bool) {
	emu := tr.emu
	if !tr.sys && !emu {
		return 0, true
	}
	sig, dirty := t.traceStop(tr, traceStop{status: tr.syscallStatus(), op: stopEntry, call: int64(t.exc.Nr), kind: freezeSyscall, prep: t.showEntry})
	if t.kill.Load() {
		return errno(EINTR), false
	}
	t.traceSend(sig)
	if dirty {
		t.retake(tr)
	}
	if emu || int32(t.exc.Nr) == -1 {
		return syscallRet(&tr.regs), false
	}
	return 0, true
}

// retake makes the system call the one that the tracer left.
func (t *Thread) retake(tr *tracee) {
	t.exc.Nr = uint64(tr.call)
	t.exc.Args = syscallArgs(&tr.regs)
}

// traceLeave stops after a system call that returned ret.
func (t *Thread) traceLeave(tr *tracee, ret uint64) {
	switch {
	case tr.sys:
		set := t.regsSet
		sig, dirty := t.traceStop(tr, traceStop{status: tr.syscallStatus(), op: stopExit, call: int64(t.exc.Nr), kind: freezeUser, prep: showExit})
		if dirty && !set && syscallRet(&tr.regs) != ret {
			t.restartCode = 0
		}
		t.traceSend(sig)
	case tr.step:
		t.stepTrap()
	}
}

// stepTrap ends a single step.
func (t *Thread) stepTrap() {
	tr := t.trace.Load()
	if tr == nil {
		return
	}
	tr.step = false
	var r vm.Regs
	if err := t.vcpu.GetRegs(&r); err != nil {
		t.fatal(err)
		return
	}
	t.forceSignal(SigInfo{Signo: SIGTRAP, Code: trapTraceCode, Addr: r.Pc()})
}

// stepping reports whether the thread is to execute one instruction only.
func (t *Thread) stepping() bool {
	tr := t.trace.Load()
	return tr != nil && tr.step
}

// traceSeccomp handles SECCOMP_RET_TRACE: the tracer decides about the call,
// and without one it fails.
func (t *Thread) traceSeccomp(data uint16) (ret uint64, ok bool) {
	tr := t.trace.Load()
	if tr == nil || tr.opts&(1<<eventSeccomp) == 0 {
		return errno(ENOSYS), false
	}
	_, dirty := t.traceStop(tr, traceStop{status: SIGTRAP | eventSeccomp<<8, msg: uint64(data), op: stopSeccomp,
		call: int64(t.exc.Nr), kind: freezeSyscall, prep: t.showSyscall})
	if t.kill.Load() {
		return errno(EINTR), false
	}
	if dirty {
		t.retake(tr)
	}
	if int32(t.exc.Nr) == -1 {
		return syscallRet(&tr.regs), false
	}
	return 0, true
}

// ---- who traces whom ----

// attach makes t traced by by. Called with k.traceMu held.
func (by *Thread) attach(t *Thread, seized bool, opts uint64) *tracee {
	if t.trace.Load() != nil || by.exited.Load() || t.exited.Load() {
		return nil
	}
	tr := &tracee{t: t, tid: t.TID, by: by, seized: seized, opts: opts, call: -1}
	if by.P.tracees == nil {
		by.P.tracees = map[int]*tracee{}
	}
	by.P.tracees[tr.tid] = tr
	t.trace.Store(tr)
	return tr
}

// release ends the tracing and lets the thread go on with the signal sig.
// Called with k.traceMu held.
func (tr *tracee) release(sig int) {
	delete(tr.by.P.tracees, tr.tid)
	tr.by = nil
	tr.sys, tr.emu, tr.step = false, false, false
	tr.t.trace.Store(nil)
	if tr.stopped {
		tr.goOn(sig)
	}
}

// goOn lets a stopped thread run. Called with k.traceMu held.
func (tr *tracee) goOn(sig int) {
	tr.data, tr.stopped = sig, false
	close(tr.resume)
}

// dropTracees lets go of what t traces, when it ends.
func (t *Thread) dropTracees() {
	k := t.P.k
	k.traceMu.Lock()
	var ended []*Process
	var kill, wake []*Thread
	for _, tr := range t.P.tracees {
		if tr.by != t {
			continue
		}
		if tr.opts&optExitKill != 0 {
			kill = append(kill, tr.t)
		}
		if tr.proc != nil {
			ended = append(ended, tr.proc)
		}
		wake = append(wake, tr.t)
		tr.release(0)
	}
	k.traceMu.Unlock()
	for _, o := range kill {
		o.P.exitGroup(SIGKILL, true)
	}
	for _, o := range wake {
		o.interrupt() // it may have to stop with its process now
	}
	for _, p := range ended {
		p.unhold()
	}
}

// unhold tells the parent of a process that has ended, after its tracer.
func (p *Process) unhold() {
	p.mu.Lock()
	p.held = false
	parent := p.parent
	p.mu.Unlock()
	if parent != nil {
		p.tellExit(parent)
	} else {
		p.reap()
	}
}

// traceEnd tells the tracer of the end of the thread. That of the first
// thread of a process counts when the process ends.
func (t *Thread) traceEnd(status int) {
	p := t.P
	k := p.k
	k.traceMu.Lock()
	tr := t.trace.Load()
	if tr == nil {
		k.traceMu.Unlock()
		return
	}
	tr.stopped = false
	if t.TID == p.PID {
		p.leadTrace = tr
		k.traceMu.Unlock()
		return
	}
	tr.gone, tr.status, tr.waited = true, status, false
	by := tr.by.P
	k.traceMu.Unlock()
	tr.notify(by, status, false)
}

// tracedBy reports whether the first thread of p is traced by a thread of by.
// tracedByOther is the same for one of another process than its parent, when
// the process ends.
func (p *Process) tracedBy(by *Process) bool {
	p.k.traceMu.Lock()
	defer p.k.traceMu.Unlock()
	tr := by.tracees[p.PID]
	return tr != nil && tr.t.P == p
}

func (p *Process) tracedByOther(parent *Process) bool {
	p.k.traceMu.Lock()
	defer p.k.traceMu.Unlock()
	tr := p.leadTrace
	return tr != nil && tr.by != nil && tr.by.P != parent
}

// tellTracer tells the tracer, which is not the parent, that p has ended.
func (p *Process) tellTracer(status int) {
	p.k.traceMu.Lock()
	tr := p.leadTrace
	if tr.by == nil { // it has gone meanwhile
		p.k.traceMu.Unlock()
		p.unhold()
		return
	}
	tr.gone, tr.proc, tr.status, tr.waited = true, p, status, false
	by := tr.by.P
	p.k.traceMu.Unlock()
	tr.notify(by, status, false)
}

// traceDone forgets that the parent traced p, which has ended: it hears of
// that as of any child.
func (p *Process) traceDone() {
	p.k.traceMu.Lock()
	defer p.k.traceMu.Unlock()
	if tr := p.leadTrace; tr != nil && tr.by != nil {
		tr.release(0)
	}
}

// traceChild makes a new thread traced like t, which makes it, if t's tracer
// asked for it. It returns the event to report once the new thread exists.
func (t *Thread) traceChild(nt *Thread, flags, exitSignal uint64) int {
	tr := t.trace.Load()
	if tr == nil || flags&CLONE_UNTRACED != 0 {
		return 0
	}
	event := eventFork
	if flags&CLONE_VFORK != 0 {
		event = eventVfork
	} else if exitSignal != SIGCHLD {
		event = eventClone
	}
	if tr.opts&(1<<event) == 0 {
		event = 0
	}
	if event == 0 && flags&CLONE_PTRACE == 0 {
		return 0
	}
	k := t.P.k
	k.traceMu.Lock()
	defer k.traceMu.Unlock()
	if tr.by == nil {
		return 0
	}
	if ntr := tr.by.attach(nt, tr.seized, tr.opts); ntr != nil {
		if ntr.seized {
			ntr.trap.Store(true)
		} else {
			nt.pending.push(SigInfo{Signo: SIGSTOP, Code: SI_USER})
		}
	}
	return event
}

// tracerPID is that of the process that traces the thread, or 0.
func (t *Thread) tracerPID() int {
	if t == nil {
		return 0
	}
	t.P.k.traceMu.Lock()
	defer t.P.k.traceMu.Unlock()
	if tr := t.trace.Load(); tr != nil && tr.by != nil {
		return tr.by.P.PID
	}
	return 0
}

func (t *Thread) traceStopped() bool {
	t.P.k.traceMu.Lock()
	defer t.P.k.traceMu.Unlock()
	tr := t.trace.Load()
	return tr != nil && tr.stopped
}

// anyTraced reports whether some thread is traced.
func (k *Kernel) anyTraced() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, t := range k.threads {
		if t.trace.Load() != nil {
			return true
		}
	}
	return false
}

// findTracee looks for a traced thread with something that wait has not
// reported yet. any reports whether one matches at all.
func (p *Process) findTracee(match func(pid, pgid int) bool, exited, keep bool) (w *waited, any bool) {
	p.k.traceMu.Lock()
	defer p.k.traceMu.Unlock()
	for _, tr := range p.tracees {
		if !match(tr.tid, tr.t.P.PGID) {
			continue
		}
		any = true
		if tr.waited || !tr.stopped && !tr.gone || tr.gone && !exited {
			continue
		}
		w = &waited{p: tr.t.P, pid: tr.tid}
		if !tr.gone {
			w.code, w.st = CLD_TRAPPED, int32(tr.status)
			if tr.group {
				w.code = CLD_STOPPED
			}
			w.status = uint32(tr.status)<<8 | 0x7F
			tr.waited = !keep
			return w, true
		}
		w.ended(tr.status)
		if !keep {
			tr.waited = true
			proc := tr.proc
			tr.release(0)
			if proc != nil {
				w.reap = proc.unhold
			}
		}
		return w, true
	}
	return nil, any
}

// ---- the system call ----

func (t *Thread) sysPtrace(req int64, pid int, addr, data uint64) uint64 {
	k := t.P.k
	switch req {
	case ptraceTraceMe:
		p := t.P
		by := p.maker.Load()
		if by == nil {
			if pp := p.parentProc(); pp != nil {
				by = pp.leader()
			}
		}
		if by == nil {
			return errno(EPERM)
		}
		k.traceMu.Lock()
		defer k.traceMu.Unlock()
		if by.attach(t, false, 0) == nil {
			return errno(EPERM)
		}
		return 0
	case ptraceAttach, ptraceSeize:
		o := k.Thread(pid)
		if o == nil {
			return errno(ESRCH)
		}
		seize := req == ptraceSeize
		if seize && (addr != 0 || data&^optMask != 0) {
			return errno(EIO)
		}
		if !seize {
			data = 0
		}
		if o.P == t.P || !t.mayTrace(o.P) {
			return errno(EPERM)
		}
		k.traceMu.Lock()
		tr := t.attach(o, seize, data)
		k.traceMu.Unlock()
		if tr == nil {
			return errno(EPERM)
		}
		if !seize {
			o.pending.push(SigInfo{Signo: SIGSTOP, Code: SI_USER, PID: int32(t.P.PID)})
		}
		o.interrupt() // also out of a stop of its process, to report it
		return 0
	}

	k.traceMu.Lock()
	tr := t.P.tracees[pid]
	if tr == nil || tr.by != t || tr.gone {
		k.traceMu.Unlock()
		return errno(ESRCH)
	}
	o := tr.t
	if req == ptraceKill {
		k.traceMu.Unlock()
		o.P.exitGroup(SIGKILL, true)
		return 0
	}
	defer k.traceMu.Unlock()
	switch req {
	case ptraceInterrupt:
		if !tr.seized {
			return errno(EIO)
		}
		tr.trap.Store(true)
		o.interrupt()
		return 0
	}
	if !tr.stopped {
		return errno(ESRCH)
	}
	mem, own := o.P.MM, t.P.MM
	le := binary.LittleEndian
	out := func(b []byte) uint64 { return errno(own.CopyOut(data, b)) }
	switch req {
	case ptracePeekText, ptracePeekData:
		var b [8]byte
		if mem.Peek(addr, b[:]) != nil {
			return errno(EIO)
		}
		return out(b[:])
	case ptracePokeText, ptracePokeData:
		var b [8]byte
		le.PutUint64(b[:], data)
		if t.patch(mem, addr, b[:]) != nil {
			return errno(EIO)
		}
		return 0
	case ptraceCont, ptraceSyscall, ptraceSingleStep, ptraceSysEmu, ptraceSysEmuStep:
		if data > NSIG {
			return errno(EIO)
		}
		tr.sys = req == ptraceSyscall
		tr.emu = req == ptraceSysEmu || req == ptraceSysEmuStep
		tr.step = req == ptraceSingleStep || req == ptraceSysEmuStep
		tr.goOn(int(data))
		return 0
	case ptraceDetach:
		if data > NSIG {
			return errno(EIO)
		}
		tr.release(int(data))
		return 0
	case ptraceListen:
		if !tr.seized || tr.status>>8 != eventStop {
			return errno(EIO)
		}
		tr.sys, tr.emu, tr.step = false, false, false
		tr.listening.Store(tr.group)
		tr.goOn(0)
		return 0
	case ptraceSetOptions:
		if data&^optMask != 0 {
			return errno(EINVAL)
		}
		tr.opts = data
		return 0
	case ptraceGetEventMsg:
		return out(le.AppendUint64(nil, tr.msg))
	case ptraceGetSigInfo:
		if tr.info == nil {
			return errno(EINVAL)
		}
		return out(tr.info.bytes())
	case ptraceSetSigInfo:
		if tr.info == nil {
			return errno(EINVAL)
		}
		raw := make([]byte, 128)
		if err := own.CopyIn(data, raw); err != nil {
			return errno(EFAULT)
		}
		*tr.info = SigInfo{Signo: int(le.Uint32(raw)), Errno: int32(le.Uint32(raw[4:])), Code: int32(le.Uint32(raw[8:])),
			Addr: le.Uint64(raw[16:]), Raw: raw}
		return 0
	case ptracePeekSigInfo:
		return t.peekSigInfo(o, addr, data)
	case ptraceGetSigMask:
		if addr != 8 {
			return errno(EINVAL)
		}
		m := o.sigmask.Load()
		if o.hasSaved {
			m = o.savedMask
		}
		return out(le.AppendUint64(nil, m))
	case ptraceSetSigMask:
		var b [8]byte
		if addr != 8 {
			return errno(EINVAL)
		}
		if err := own.CopyIn(data, b[:]); err != nil {
			return errno(EFAULT)
		}
		o.sigmask.Store(le.Uint64(b[:]) &^ unblockable)
		o.hasSaved = false
		return 0
	case ptraceGetSyscallInfo:
		b := tr.syscallInfo()
		if err := own.CopyOut(data, b[:min(addr, uint64(len(b)))]); err != nil {
			return errno(EFAULT)
		}
		return uint64(len(b))
	case ptraceGetRegSet, ptraceSetRegSet:
		var iov [16]byte
		if err := own.CopyIn(data, iov[:]); err != nil {
			return errno(EFAULT)
		}
		base, n := le.Uint64(iov[:]), le.Uint64(iov[8:])
		b := tr.regSet(addr, o.vcpu)
		if b == nil {
			return errno(EINVAL)
		}
		b = b[:min(n, uint64(len(b)))]
		if req == ptraceGetRegSet {
			if err := own.CopyOut(base, b); err != nil {
				return errno(EFAULT)
			}
		} else {
			if err := own.CopyIn(base, b); err != nil {
				return errno(EFAULT)
			}
			if err := tr.setRegSet(addr, b, o.vcpu); err != nil {
				return errno(err)
			}
			tr.dirty = true
		}
		return errno(own.CopyOut(data+8, le.AppendUint64(nil, uint64(len(b)))))
	}
	if ret, ok := t.archPtrace(tr, req, addr, data); ok {
		return ret
	}
	return errno(EIO)
}

// peekSigInfo copies pending signals of a tracee.
func (t *Thread) peekSigInfo(o *Thread, addr, data uint64) uint64 {
	var a [16]byte // struct ptrace_peeksiginfo_args
	if err := t.P.MM.CopyIn(addr, a[:]); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	off, flags, n := le.Uint64(a[:]), le.Uint32(a[8:]), int(int32(le.Uint32(a[12:])))
	if flags&^1 != 0 || n < 0 {
		return errno(EINVAL)
	}
	q := &o.pending
	if flags&1 != 0 {
		q = &o.P.sharedPending
	}
	q.mu.Lock()
	infos := append([]SigInfo(nil), q.info...)
	q.mu.Unlock()
	if off > uint64(len(infos)) {
		return 0
	}
	infos = infos[off:]
	infos = infos[:min(n, len(infos))]
	for i := range infos {
		if err := t.P.MM.CopyOut(data+uint64(128*i), infos[i].bytes()); err != nil {
			return errno(EFAULT)
		}
	}
	return uint64(len(infos))
}

// syscallInfo is struct ptrace_syscall_info of a stopped tracee.
func (tr *tracee) syscallInfo() []byte {
	le := binary.LittleEndian
	b := make([]byte, 24)
	b[0] = byte(tr.op)
	le.PutUint32(b[4:], auditArch)
	le.PutUint64(b[8:], tr.regs.Pc())
	le.PutUint64(b[16:], tr.regs.Sp())
	switch tr.op {
	case stopEntry, stopSeccomp:
		b = le.AppendUint64(b, uint64(tr.call))
		for _, a := range tr.args {
			b = le.AppendUint64(b, a)
		}
		if tr.op == stopSeccomp {
			b = le.AppendUint32(b, uint32(tr.msg))
		}
	case stopExit:
		ret := syscallRet(&tr.regs)
		b = le.AppendUint64(b, ret)
		failed := byte(0)
		if int64(ret) < 0 && int64(ret) >= -4095 {
			failed = 1
		}
		b = append(b, failed)
	}
	return b
}
