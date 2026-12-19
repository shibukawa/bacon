package kernel

import (
	. "github.com/shibukawa/bacon/internal/linux"
)

// Job control: SIGSTOP, SIGTSTP, SIGTTIN and SIGTTOU with the default action
// stop every thread of the process until SIGCONT (or SIGKILL) arrives.

// siginfo codes for SIGCHLD.
const (
	CLD_EXITED    = 1
	CLD_KILLED    = 2
	CLD_TRAPPED   = 4
	CLD_STOPPED   = 5
	CLD_CONTINUED = 6
)

const stopSignals = 1<<(SIGSTOP-1) | 1<<(SIGTSTP-1) | 1<<(SIGTTIN-1) | 1<<(SIGTTOU-1)

func isStopSignal(sig int) bool { return sig > 0 && sig <= 64 && sigBit(sig)&stopSignals != 0 }

// jobControlOnSend applies the side effects of generating sig, which happen
// whether the signal is blocked, ignored or handled: SIGCONT resumes a
// stopped process and discards pending stop signals; a stop signal discards
// a pending SIGCONT.
func (p *Process) jobControlOnSend(sig int) {
	switch {
	case sig == SIGCONT:
		p.discardPending(stopSignals)
		p.groupContinue()
	case isStopSignal(sig):
		p.discardPending(sigBit(SIGCONT))
	}
}

func (p *Process) discardPending(mask uint64) {
	p.sharedPending.discard(mask)
	p.mu.Lock()
	ts := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		ts = append(ts, t)
	}
	p.mu.Unlock()
	for _, t := range ts {
		t.pending.discard(mask)
	}
}

// groupStop stops the process: called by the thread that dequeued sig.
func (p *Process) groupStop(sig int) {
	p.mu.Lock()
	if p.exiting || p.stoppedFlag.Load() {
		p.mu.Unlock()
		return
	}
	p.stopCh = make(chan struct{})
	p.stopGen.Add(1)
	p.stopSig.Store(int32(sig))
	p.stoppedFlag.Store(true)
	p.stopReport, p.contReport = sig, false
	ts := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		ts = append(ts, t)
	}
	parent := p.parent
	p.mu.Unlock()
	// Other threads stop when they next return to user mode; kick those
	// running guest code.
	for _, t := range ts {
		t.interrupt()
	}
	p.notifyParent(parent, CLD_STOPPED, sig)
}

// groupContinue resumes a stopped process.
func (p *Process) groupContinue() {
	p.mu.Lock()
	if !p.stoppedFlag.Load() {
		p.mu.Unlock()
		return
	}
	p.stoppedFlag.Store(false)
	close(p.stopCh)
	p.stopCh = nil
	p.stopReport, p.contReport = 0, true
	parent := p.parent
	ts := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		ts = append(ts, t)
	}
	p.mu.Unlock()
	for _, t := range ts {
		if tr := t.trace.Load(); tr != nil && tr.seized {
			tr.trap.Store(true) // its tracer hears of it, too
			t.interrupt()
		}
	}
	p.notifyParent(parent, CLD_CONTINUED, SIGCONT)
}

// notifyParent reports a stop or continue: SIGCHLD unless the parent set
// SA_NOCLDSTOP, and a wake-up for its wait calls.
func (p *Process) notifyParent(parent *Process, code, status int) {
	if parent == nil {
		return
	}
	parent.Sig.mu.Lock()
	act := parent.Sig.act[SIGCHLD-1]
	parent.Sig.mu.Unlock()
	if act.Flags&SA_NOCLDSTOP == 0 {
		parent.signal(SigInfo{Signo: SIGCHLD, Code: int32(code), PID: int32(p.PID), UID: p.Creds.UID, Status: int32(status)})
	}
	parent.childEv.Notify()
}

// waitWhileStopped parks the thread while its process is stopped. It
// returns true if the thread was killed meanwhile. restart is the
// interrupted system call's restart code (0: none), for a checkpoint taken
// meanwhile.
func (t *Thread) waitWhileStopped(restart uint64) bool {
	p := t.P
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	for {
		p.mu.Lock()
		ch := p.stopCh
		p.mu.Unlock()
		if t.kill.Load() {
			return true
		}
		if tr := t.trace.Load(); ch == nil || tr != nil && (!tr.listening.Load() || tr.trap.Load()) {
			return false
		}
		want := p.k.M.VPWanted()
		parked := false
	wait:
		for {
			select {
			case <-ch:
				break wait
			case <-t.wake:
				if t.P.k.fz.requested() && !t.kill.Load() {
					// The copy runs the interrupted call again, if any,
					// once its process is continued.
					kind := freezeUser
					if restart != 0 {
						kind = freezeSyscall
					}
					t.freezePoint(kind, nil)
					parked = true
					continue
				}
				break wait
			case <-want:
				// Lend the idle VP to a runnable thread.
				want = nil
				if err := t.vcpu.Park(); err != nil {
					t.fatal(err)
					return true
				}
				parked = true
			}
		}
		if parked && t.unpark(nil) != nil {
			return true
		}
	}
}

// waitEvent is a state change a wait call can report.
type waitEvent int

const (
	waitExited waitEvent = iota + 1
	waitStopped
	waitContinued
)

// takeStopEvent returns (and unless keep, consumes) a pending stop or
// continue report of child c, for its parent by, that options ask for.
func (c *Process) takeStopEvent(by *Process, options int, keep bool) (waitEvent, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.zombie || by != nil && c.tracedBy(by) {
		return 0, 0 // or the tracer hears of it, which is the parent itself
	}
	if options&WUNTRACED != 0 && c.stopReport != 0 {
		sig := c.stopReport
		if !keep {
			c.stopReport = 0
		}
		return waitStopped, sig
	}
	if options&WCONTINUED != 0 && c.contReport {
		if !keep {
			c.contReport = false
		}
		return waitContinued, SIGCONT
	}
	return 0, 0
}

// group returns the processes in process group pgid.
func (k *Kernel) group(pgid int) []*Process {
	k.mu.Lock()
	defer k.mu.Unlock()
	var ps []*Process
	for _, p := range k.procs {
		if p.PGID == pgid {
			ps = append(ps, p)
		}
	}
	return ps
}

// signalGroup sends sig to every process in process group pgid.
func (k *Kernel) signalGroup(pgid, sig int) {
	for _, p := range k.group(pgid) {
		p.signal(SigInfo{Signo: sig, Code: SI_KERNEL})
	}
}

// orphanedGroup reports whether no member of process group pgid has a
// parent in another group of the same session: nobody could continue it.
func (k *Kernel) orphanedGroup(pgid int) bool {
	for _, p := range k.group(pgid) {
		p.mu.Lock()
		parent, zombie := p.parent, p.zombie
		p.mu.Unlock()
		if !zombie && parent != nil && parent.PGID != pgid && parent.SID == p.SID {
			return false
		}
	}
	return true
}

// backgroundAccess applies job control to a read (SIGTTIN) or write
// (SIGTTOU) of terminal t by a process outside its foreground group. It
// returns nil if the access may go ahead, EIO if it fails, or ERESTARTSYS
// after stopping the caller's process group.
func (t *TTY) backgroundAccess(th *Thread, sig int) error {
	p := th.P
	t.mu.Lock()
	fg, sid := t.fg, t.sid
	t.mu.Unlock()
	if p.ctty.Load() != t || fg == 0 || p.PGID == fg || p.SID != sid {
		return nil
	}
	p.Sig.mu.Lock()
	h := p.Sig.act[sig-1].Handler
	p.Sig.mu.Unlock()
	if h == sigIgn || th.sigmask.Load()&sigBit(sig) != 0 {
		if sig == SIGTTOU {
			return nil
		}
		return EIO
	}
	if p.k.orphanedGroup(p.PGID) {
		return EIO
	}
	p.k.signalGroup(p.PGID, sig)
	return ERESTARTSYS
}
