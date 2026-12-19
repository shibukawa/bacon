package kernel

import (
	. "github.com/shibukawa/bacon/internal/linux"
)

// Orphans. A child belongs to the thread that created it: when that thread
// ends, the child goes to another thread of the process, and when the whole
// process ends, to the nearest ancestor that is a child subreaper
// (PR_SET_CHILD_SUBREAPER) and still lives, else to init. Each time, the
// threads of the child that asked for it (PR_SET_PDEATHSIG) get their
// parent-death signal, so a child that wants to die with its parent must
// be created by a thread that lives as long as the parent.

// orphanThreadKids hands the children that thread t of p created to another
// thread of p, as t ends and others live on.
func (p *Process) orphanThreadKids(t *Thread) {
	p.mu.Lock()
	if p.exiting {
		// All its threads are going (exit_group, a fatal signal): none would
		// keep them, the reaper takes them when the last one is gone.
		p.mu.Unlock()
		return
	}
	heir := 0
	for tid := range p.threads {
		if heir == 0 || tid == p.PID {
			heir = tid
		}
	}
	var kids []*Process
	for _, c := range p.children {
		c.mu.Lock()
		if c.parentTID == t.TID {
			c.parentTID = heir
			kids = append(kids, c)
		}
		c.mu.Unlock()
	}
	p.mu.Unlock()
	for _, c := range kids {
		c.parentDied(p)
	}
}

// orphan hands kids, the children of p that exits, to their new reaper.
// initp is the container's init.
func (p *Process) orphan(kids map[int]*Process, initp *Process) {
	if len(kids) == 0 {
		return
	}
	for {
		reaper := p.reaper(initp)
		reaper.mu.Lock()
		if reaper.adoptOff && reaper != initp {
			// It is exiting too and has handed on its children: look again.
			reaper.mu.Unlock()
			continue
		}
		heir := 0
		for tid := range reaper.threads {
			if heir == 0 || tid == reaper.PID {
				heir = tid
			}
		}
		var zombies []*Process
		for pid, c := range kids {
			c.mu.Lock()
			c.parent, c.parentTID = reaper, heir
			c.exitSignal = SIGCHLD // nobody may make init take another
			if c.zombie && !c.reaped {
				zombies = append(zombies, c)
			}
			c.mu.Unlock()
			reaper.children[pid] = c
		}
		reaper.mu.Unlock()
		for _, c := range kids {
			c.parentDied(p)
		}
		// Children that had exited already are news to their new parent.
		for _, c := range zombies {
			c.mu.Lock()
			status := c.status
			c.mu.Unlock()
			c.notifyExit(reaper, status)
		}
		reaper.childEv.Notify()
		return
	}
}

// reaper is the process that takes the orphans of p: the nearest ancestor
// that is a subreaper and has not begun to exit, or init.
func (p *Process) reaper(initp *Process) *Process {
	p.mu.Lock()
	q := p.parent
	p.mu.Unlock()
	for q != nil && q != initp {
		q.mu.Lock()
		ok := q.subreaper && !q.exiting && !q.adoptOff && len(q.threads) > 0
		next := q.parent
		q.mu.Unlock()
		if ok {
			return q
		}
		q = next
	}
	return initp
}

// parentDied sends the parent-death signals that the threads of c asked
// for. dead is the process whose thread ended.
func (c *Process) parentDied(dead *Process) {
	c.mu.Lock()
	var sigs []int
	for _, t := range c.threads {
		if s := int(t.pdeathSig.Load()); s != 0 {
			sigs = append(sigs, s)
		}
	}
	c.mu.Unlock()
	for _, s := range sigs {
		c.signal(SigInfo{Signo: s, Code: SI_USER, PID: int32(dead.PID), UID: dead.Creds.UID})
	}
}

func (t *Thread) prctlPdeathsig(set bool, a1 uint64) uint64 {
	if set {
		if a1 > NSIG {
			return errno(EINVAL)
		}
		t.pdeathSig.Store(int32(a1))
		return 0
	}
	var b [4]byte
	b[0], b[1], b[2], b[3] = byte(t.pdeathSig.Load()), 0, 0, 0
	return errno(t.P.MM.CopyOut(a1, b[:]))
}

func (t *Thread) prctlSubreaper(set bool, a1 uint64) uint64 {
	p := t.P
	if set {
		p.mu.Lock()
		p.subreaper = a1 != 0
		p.mu.Unlock()
		return 0
	}
	p.mu.Lock()
	v := p.subreaper
	p.mu.Unlock()
	var b [4]byte
	if v {
		b[0] = 1
	}
	return errno(p.MM.CopyOut(a1, b[:]))
}
