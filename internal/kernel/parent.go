package kernel

import . "github.com/shibukawa/bacon/internal/linux"

// What happens to children when their parent, or the thread of it that made
// them, ends.

// threadGone sends the children that t made the signal they asked for with
// PR_SET_PDEATHSIG. As on Linux it goes by the thread, not the process.
func (t *Thread) threadGone() {
	p := t.P
	p.mu.Lock()
	if p.exiting {
		// The whole process goes: giveAway signals the children once
		// they have their new parent, as Linux's forget_original_parent
		// does, so that the signal's handler sees it.
		p.mu.Unlock()
		return
	}
	var kids []*Process
	for _, c := range p.children {
		if c.maker.CompareAndSwap(t, nil) {
			kids = append(kids, c)
		}
	}
	p.mu.Unlock()
	for _, c := range kids {
		c.parentGone(p)
	}
}

// parentGone sends p its parent-death signal, from the parent that ended
// (Linux: SEND_SIG_NOINFO from that task).
func (p *Process) parentGone(parent *Process) {
	if sig := int(p.deathSig.Load()); sig != 0 {
		p.signal(SigInfo{Signo: sig, Code: SI_USER, PID: int32(parent.PID), UID: parent.creds().UID})
	}
}

// heir is who gets the children of p when it exits: the nearest ancestor
// that asked for them (PR_SET_CHILD_SUBREAPER), or init.
func (p *Process) heir() *Process {
	for a := p.parentProc(); a != nil; a = a.parentProc() {
		a.mu.Lock()
		ok := a.subreaper && !a.exiting && !a.zombie
		a.mu.Unlock()
		if ok {
			return a
		}
	}
	p.k.mu.Lock()
	defer p.k.mu.Unlock()
	if p.k.init == p {
		return nil
	}
	return p.k.init
}

func (p *Process) parentProc() *Process {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.parent
}

// giveAway hands the children of the exiting p to its heir.
func (p *Process) giveAway() {
	heir := p.heir()
	if heir == nil {
		return
	}
	p.mu.Lock()
	kids := p.children
	p.children = map[int]*Process{}
	p.mu.Unlock()
	if len(kids) == 0 {
		return
	}
	var dead []*Process
	heir.mu.Lock()
	for pid, c := range kids {
		c.mu.Lock()
		c.parent = heir
		c.exitSignal = SIGCHLD
		if c.zombie && !c.reaped {
			dead = append(dead, c)
		}
		c.mu.Unlock()
		heir.children[pid] = c
	}
	heir.mu.Unlock()
	for _, c := range kids {
		c.maker.Store(nil)
		c.parentGone(p)
	}
	for _, c := range dead {
		c.tellExit(heir) // which did not hear of it yet
	}
	heir.childEv.Notify()
}

// tellExit tells the parent that p has exited, or reaps p if the parent
// does not want to know.
func (p *Process) tellExit(parent *Process) {
	p.mu.Lock()
	status, sig := p.status, p.exitSignal
	p.mu.Unlock()
	code, st := int32(CLD_EXITED), int32(status>>8&0xff)
	if status&0x7f != 0 {
		code, st = CLD_KILLED, int32(status&0x7f)
	}
	parent.Sig.mu.Lock()
	act := parent.Sig.act[SIGCHLD-1]
	parent.Sig.mu.Unlock()
	if sig == SIGCHLD && (act.Handler == sigIgn || act.Flags&SA_NOCLDWAIT != 0) {
		p.reap()
	} else if sig != 0 {
		parent.signal(SigInfo{Signo: sig, Code: code, PID: int32(p.PID), UID: p.Creds.UID, Status: st})
	}
	parent.childEv.Notify()
}
