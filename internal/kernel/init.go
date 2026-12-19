package kernel

import (
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
)

// docker run --init puts a small program before the one of the container: as
// process 1 it passes signals on, reaps the processes that nobody waits for,
// and ends with the program's exit code. Here the kernel itself is that
// process 1: it has no threads and runs no code.

// initPath is how the process appears in ps, as in Docker.
const initPath = "/sbin/docker-init"

// initHandler stands for the handlers of process 1. Nothing jumps to it.
const initHandler = 4096

// spawnInit makes process 1 in front of p, which gets its PID afterwards.
func (k *Kernel) spawnInit(p *Process, argv []string) error {
	asid, err := k.allocASID()
	if err != nil {
		return err
	}
	as, err := mm.New(k.M.Mem, asid)
	if err != nil {
		k.freeASID(asid)
		return ENOMEM
	}
	in := &Process{
		Done: make(chan struct{}), k: k, threads: map[int]*Thread{}, children: map[int]*Process{},
		FDs: NewFDTable(), Sig: newSigHand(), rlimits: map[int][2]uint64{}, start: time.Now(),
		FS:  &FSContext{Root: k.Root, Cwd: k.Root, Umask: 0o022},
		Exe: initPath, Argv: append([]string{initPath, "--"}, argv...), Comm: "docker-init",
		initFor: p,
	}
	in.Creds.bounding, in.Creds.permitted, in.Creds.effective = p.Creds.bounding, p.Creds.bounding, p.Creds.bounding
	in.setMM(as)
	for i := range in.Sig.act {
		in.Sig.act[i].Handler = initHandler
	}
	in.Sig.act[SIGCHLD-1].Handler = sigIgn // children that end are reaped at once
	in.PID = k.allocID()
	in.PGID, in.SID = in.PID, in.PID
	k.mu.Lock()
	k.procs[in.PID] = in
	k.init = in
	k.mu.Unlock()
	p.parent = in
	return nil
}

// dropInit undoes spawnInit when the program cannot run.
func (k *Kernel) dropInit(in *Process) {
	k.mu.Lock()
	delete(k.procs, in.PID)
	if k.init == in {
		k.init = nil
	}
	k.mu.Unlock()
	in.MM.Release()
	k.freeASID(in.MM.ASID)
}

// endInit ends process 1 like the program it stands for, which just ended
// with the wait status given.
func (p *Process) endInit(status int) {
	p.mu.Lock()
	p.exiting, p.status = true, status
	p.mu.Unlock()
	p.exit()
}
