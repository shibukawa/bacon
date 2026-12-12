//go:build windows && arm64

// Package kernel implements the Linux system call interface for guest
// programs running at EL0 in a WHP partition.
package kernel

import (
	"errors"
	"fmt"
	"github.com/shibukawa/tct/internal/whp"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/tct/internal/arm64"
	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vfs"
	"github.com/shibukawa/tct/internal/vm"
)

// Kernel is one container's kernel instance.
type Kernel struct {
	M           *vm.Machine
	Root        *vfs.Inode
	Hostname    string
	Trace       io.Writer // strace-like output when non-nil
	TraceFaults bool
	Boot        time.Time

	mu      sync.Mutex
	procs   map[int]*Process
	threads map[int]*Thread
	nextID  int
	asids   [256]bool
	init    *Process
	done    chan struct{}
	exit    int

	futex       futexTable
	ptsInode    *vfs.Inode
	ipcs        *ipcState
	running     sync.WaitGroup // thread goroutines (each owns a vCPU)
	sigtramp    uint64         // guest PA of the shared sigreturn trampoline page
	unsupported sync.Map
	Net         *NetConfig
	sharedObjs  map[*vfs.Inode]*mm.SharedObject
}

// NewKernel creates a kernel for a container whose root is root.
func NewKernel(m *vm.Machine, root *vfs.Inode) (*Kernel, error) {
	k := &Kernel{
		M: m, Root: root, Hostname: "tct", Boot: time.Now(),
		procs: map[int]*Process{}, threads: map[int]*Thread{},
		nextID: 1, done: make(chan struct{}),
	}
	k.asids[0] = true
	pa, err := m.Mem.AllocPage()
	if err != nil {
		return nil, err
	}
	copy(m.Mem.Page(pa), arm64.Words(arm64.MOVZ(8, SYS_RT_SIGRETURN, 0), arm64.SVC(0)))
	k.sigtramp = pa
	return k, nil
}

func (k *Kernel) allocID() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	for {
		id := k.nextID
		k.nextID++
		if k.nextID > 4194304 {
			k.nextID = 2
		}
		if _, ok := k.threads[id]; !ok {
			if _, ok := k.procs[id]; !ok {
				return id
			}
		}
	}
}

func (k *Kernel) allocASID() (uint16, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i := 1; i < len(k.asids); i++ {
		if !k.asids[i] {
			k.asids[i] = true
			return uint16(i), nil
		}
	}
	return 0, EAGAIN
}

func (k *Kernel) freeASID(a uint16) {
	k.mu.Lock()
	k.asids[a] = false
	k.mu.Unlock()
}

// Wait blocks until the init process exits and returns its exit status
// (shell convention: 128+sig for signals).
func (k *Kernel) Wait() int {
	<-k.done
	k.running.Wait()
	return k.exit
}

func (k *Kernel) Process(pid int) *Process {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.procs[pid]
}

func (k *Kernel) Thread(tid int) *Thread {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.threads[tid]
}

// Creds are process credentials.
type Creds struct {
	UID, EUID, SUID, FSUID uint32
	GID, EGID, SGID, FSGID uint32
	Groups                 []uint32
}

// FSContext is root/cwd/umask (shared with CLONE_FS).
type FSContext struct {
	mu    sync.Mutex
	Root  *vfs.Inode
	Cwd   *vfs.Inode
	Umask uint32
}

func (c *FSContext) clone() *FSContext {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &FSContext{Root: c.Root, Cwd: c.Cwd, Umask: c.Umask}
}

type Process struct {
	k         *Kernel
	PID       int
	mu        sync.Mutex
	parent    *Process
	PGID, SID int

	MM    *mm.AddressSpace
	FDs   *FDTable
	FS    *FSContext
	Sig   *SigHand
	Creds Creds

	threads  map[int]*Thread
	children map[int]*Process

	Exe  string
	Argv []string
	Envp []string
	Comm string

	// Exit state.
	exiting       bool
	zombie        bool
	status        int // wait status
	reaped        bool
	childEv       WaitQueue // children changed state
	sharedPending sigQueue
	vforkDone     chan struct{}
	rlimits       map[int][2]uint64
	itimer        *time.Timer
	start         time.Time
	ctty          *TTY
	cpuNs         atomic.Int64
	Done          chan struct{} // closed when the process exits
	shmAtt        map[uint64]*shmSeg
	timers        *timerTable
	mmShared      bool // vfork child borrowing the parent's address space
	exitSignal    int
}

type Thread struct {
	TID  int
	P    *Process
	vcpu *vm.VCPU

	sigmask        atomic.Uint64
	savedMask      uint64 // restored after sigsuspend/ppoll
	hasSaved       bool
	pending        sigQueue
	altSP, altSize uint64
	altFlags       int
	clearTID       uint64
	robust         uint64

	// wake is signalled when a signal arrives so blocking syscalls return.
	wake    chan struct{}
	inGuest atomic.Bool
	exited  atomic.Bool

	start   vm.Regs
	exc     vm.Exception
	regsSet bool // the syscall set the full context; don't write X0
	kill    atomic.Bool
	// For restart after signal.
	restartCode uint64
}

// Pending signal queue.
type sigQueue struct {
	mu   sync.Mutex
	mask uint64
	info []SigInfo
}

func (q *sigQueue) push(si SigInfo) {
	q.mu.Lock()
	bit := uint64(1) << (si.Signo - 1)
	if si.Signo < 32 && q.mask&bit != 0 {
		q.mu.Unlock()
		return // standard signals don't queue
	}
	q.mask |= bit
	q.info = append(q.info, si)
	q.mu.Unlock()
}

// pop removes the lowest pending signal not in blocked.
func (q *sigQueue) pop(blocked uint64) (SigInfo, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	avail := q.mask &^ blocked
	if avail == 0 {
		return SigInfo{}, false
	}
	sig := 1
	for avail&1 == 0 {
		avail >>= 1
		sig++
	}
	for i, si := range q.info {
		if si.Signo == sig {
			q.info = append(q.info[:i], q.info[i+1:]...)
			still := false
			for _, o := range q.info {
				if o.Signo == sig {
					still = true
				}
			}
			if !still {
				q.mask &^= 1 << (sig - 1)
			}
			return si, true
		}
	}
	q.mask &^= 1 << (sig - 1)
	return SigInfo{Signo: sig}, true
}

func (q *sigQueue) pending() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.mask
}

// SpawnOptions describes the container's first process.
type SpawnOptions struct {
	Path     string
	Argv     []string
	Envp     []string
	Cwd      string
	UID, GID uint32
	Stdin    *File
	Stdout   *File
	Stderr   *File
	TTY      *TTY
}

// Spawn creates the init process.
func (k *Kernel) Spawn(o SpawnOptions) (*Process, error) {
	p := &Process{
		Done:       make(chan struct{}),
		exitSignal: SIGCHLD,
		k:          k, threads: map[int]*Thread{}, children: map[int]*Process{},
		FDs: NewFDTable(), Sig: newSigHand(), rlimits: map[int][2]uint64{}, start: time.Now(),
	}
	p.Creds = Creds{UID: o.UID, EUID: o.UID, SUID: o.UID, FSUID: o.UID, GID: o.GID, EGID: o.GID, SGID: o.GID, FSGID: o.GID}
	p.FS = &FSContext{Root: k.Root, Cwd: k.Root, Umask: 0o022}
	if o.Cwd != "" {
		w := vfs.Walker{Root: k.Root}
		if d, err := w.Lookup(k.Root, o.Cwd, true); err == nil && d.IsDir() {
			p.FS.Cwd = d
		}
	}
	p.PID = k.allocID()
	p.PGID, p.SID = p.PID, p.PID
	p.ctty = o.TTY
	if o.TTY != nil {
		o.TTY.setSession(p.SID, p.PGID)
	}
	for i, f := range []*File{o.Stdin, o.Stdout, o.Stderr} {
		if f != nil {
			p.FDs.InstallAt(i, f, false)
		}
	}
	t := &Thread{TID: p.PID, P: p, wake: make(chan struct{}, 1)}
	k.mu.Lock()
	k.procs[p.PID] = p
	k.threads[t.TID] = t
	if k.init == nil {
		k.init = p
	}
	k.mu.Unlock()
	p.threads[t.TID] = t
	if err := t.execve(o.Path, o.Argv, o.Envp); err != nil {
		k.mu.Lock()
		delete(k.procs, p.PID)
		delete(k.threads, t.TID)
		if k.init == p {
			k.init = nil
		}
		k.mu.Unlock()
		return nil, err
	}
	t.regsSet = false
	k.running.Add(1)
	go t.run()
	return p, nil
}

// run is the thread's main loop on a locked OS thread with its own vCPU.
func (t *Thread) run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer t.P.k.running.Done()
	v, err := t.P.k.M.AcquireVCPU()
	if err != nil {
		fmt.Fprintf(os.Stderr, "tct: thread %d: %v\n", t.TID, err)
		t.exitThread(128 + SIGKILL)
		return
	}
	t.vcpu = v
	defer v.Release()
	dbg := os.Getenv("TCT_DEBUG") != ""
	if dbg {
		fmt.Fprintf(os.Stderr, "thread %d got vcpu %d pc=%#x sp=%#x\n", t.TID, v.Index, t.start.PC, t.start.SP)
	}
	t.loadContext(&t.start)
	if dbg {
		go func() {
			for !t.exited.Load() {
				time.Sleep(2 * time.Second)
				if t.inGuest.Load() {
					v.Cancel()
				}
			}
		}()
		fmt.Fprintf(os.Stderr, "thread %d loaded\n", t.TID)
	}
	flush := true
	for {
		if t.kill.Load() {
			t.exitThread(0)
			return
		}
		as := t.P.MM
		if err := v.SetTTBR0(as.TTBR0()); err != nil {
			t.fatal(err)
			return
		}
		if t.deliverSignals() {
			continue
		}
		// Publish inGuest before sampling the TLB generation: a thread that
		// changes mappings bumps the generation and then checks inGuest, so
		// either it sees us (and kicks us) or we see its new generation.
		t.inGuest.Store(true)
		gen := as.TLBGen.Load()
		if gen != v.FlushGen || alwaysFlush {
			flush = true
			v.FlushGen = gen
		}
		if t.kill.Load() || t.signalPending() {
			t.inGuest.Store(false)
			continue
		}
		before := time.Now()
		err := v.Run(flush, &t.exc)
		t.P.cpuNs.Add(int64(time.Since(before)))
		t.inGuest.Store(false)
		flush = false
		if errors.Is(err, vm.ErrCanceled) {
			if dbg {
				vals := make([]uint64, 5)
				v.Get([]whp.Reg{whp.Pc, whp.Pstate, whp.ElrEl1, whp.EsrEl1, whp.SpEl0}, vals)
				fmt.Fprintf(os.Stderr, "thread %d canceled: pc=%#x pstate=%#x elr=%#x esr=%#x sp0=%#x"+NL, t.TID, vals[0], vals[1], vals[2], vals[3], vals[4])
			}
			continue
		}
		if err != nil {
			t.fatal(err)
			return
		}
		if t.handleException() {
			return // thread exited
		}
		// Shootdown: if this exception changed mappings, kick the other
		// threads sharing the address space so they flush their TLBs.
		if as.TLBGen.Load() != gen {
			t.P.kickOthers(t, as)
		}
		as.ReleasePending()
	}
}

func (t *Thread) fatal(err error) {
	fmt.Fprintf(os.Stderr, "tct: pid %d tid %d: %v\n", t.P.PID, t.TID, err)
	t.P.exitGroup(128+SIGKILL, true)
	t.exitThread(0)
}

// loadContext writes a full register context into the vCPU.
func (t *Thread) loadContext(r *vm.Regs) {
	if err := t.vcpu.SetRegs(r); err != nil {
		t.fatal(err)
	}
}

// handleException processes one EL0 exception. Returns true if the thread is gone.
func (t *Thread) handleException() bool {
	e := &t.exc
	ec := arm64.ESRClass(e.ESR)
	switch ec {
	case arm64.ECSVC64:
		nr := e.X[8]
		t.regsSet = false
		ret := t.syscall(nr, e.X[0], e.X[1], e.X[2], e.X[3], e.X[4], e.X[5])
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
		if err := t.vcpu.ReturnToUser(e.ELR, e.SPSR, ret); err != nil {
			t.fatal(err)
			return true
		}
		return false
	case arm64.ECDAbortLower, arm64.ECIAbortLower:
		fsc := arm64.AbortFSC(e.ESR)
		write := ec == arm64.ECDAbortLower && arm64.AbortWnR(e.ESR)
		// Cache maintenance ops report WnR=1 (CM bit 8); treat as read.
		if e.ESR&(1<<8) != 0 {
			write = false
		}
		var r mm.FaultResult
		switch {
		case arm64.FSCIsTranslation(fsc), arm64.FSCIsPermission(fsc), arm64.FSCIsAccessFlag(fsc):
			r = t.P.MM.HandleFault(e.FAR, write, ec == arm64.ECIAbortLower)
		case fsc == 0x21: // alignment
			t.forceSignal(SigInfo{Signo: SIGBUS, Code: 1, Addr: e.FAR})
			return t.resume()
		default:
			r = mm.FaultSegv
		}
		if k := t.P.k; k.Trace != nil && k.TraceFaults {
			fmt.Fprintf(k.Trace, "[%d] fault pc=%#x far=%#x esr=%#x write=%v -> %d\n", t.TID, e.ELR, e.FAR, e.ESR, write, r)
		}
		switch r {
		case mm.FaultHandled:
			return t.resume()
		case mm.FaultAccess:
			t.forceSignal(SigInfo{Signo: SIGSEGV, Code: 2, Addr: e.FAR})
		case mm.FaultOOM:
			t.forceSignal(SigInfo{Signo: SIGKILL})
		default:
			t.forceSignal(SigInfo{Signo: SIGSEGV, Code: 1, Addr: e.FAR})
		}
		return t.resume()
	case arm64.ECBRK64:
		t.forceSignal(SigInfo{Signo: SIGTRAP, Code: 1, Addr: e.ELR})
		return t.resume()
	case arm64.ECPCAlign, arm64.ECSPAlign:
		t.forceSignal(SigInfo{Signo: SIGBUS, Code: 1, Addr: e.FAR})
		return t.resume()
	case arm64.ECFP64:
		t.forceSignal(SigInfo{Signo: SIGFPE, Addr: e.ELR})
		return t.resume()
	case arm64.ECSysReg:
		if t.emulateSysReg() {
			return t.resume()
		}
		t.forceSignal(SigInfo{Signo: SIGILL, Code: 1, Addr: e.ELR})
		return t.resume()
	default:
		if t.P.k.Trace != nil {
			fmt.Fprintf(t.P.k.Trace, "[%d] exception ec=%#x esr=%#x elr=%#x far=%#x vec=%d\n", t.TID, ec, e.ESR, e.ELR, e.FAR, e.Vector)
		}
		t.forceSignal(SigInfo{Signo: SIGILL, Code: 1, Addr: e.ELR})
		return t.resume()
	}
}

// resume returns to EL0 at the faulting instruction (or wherever signal
// delivery points it).
func (t *Thread) resume() bool {
	if t.exited.Load() {
		return true
	}
	if err := t.vcpu.ResumeUser(t.exc.ELR, t.exc.SPSR); err != nil {
		t.fatal(err)
		return true
	}
	return false
}

// emulateSysReg handles EL0 accesses to registers like MRS CTR_EL0 or
// ID registers that trap.
func (t *Thread) emulateSysReg() bool {
	iss := t.exc.ESR & 0x1FFFFFF
	if iss&1 == 0 {
		return false // only reads
	}
	rt := int(iss>>5) & 0x1F
	op0 := (iss >> 20) & 3
	op2 := (iss >> 17) & 7
	op1 := (iss >> 14) & 7
	crn := (iss >> 10) & 0xF
	crm := (iss >> 1) & 0xF
	var val uint64
	switch {
	case op0 == 3 && op1 == 0 && crn == 0: // ID registers: report minimal features
		val = 0
		if crm == 0 && op2 == 0 {
			val = 0x410FD4F0 // MIDR: generic
		}
	default:
		return false
	}
	t.exc.ELR += 4
	if rt != 31 {
		names := []vmReg{vmXn(rt)}
		t.vcpu.Set(names, []uint64{val})
	}
	return true
}

// exitThread terminates the calling thread.
func (t *Thread) exitThread(code int) {
	if t.exited.Swap(true) {
		return
	}
	p := t.P
	k := p.k
	if t.clearTID != 0 {
		var z [4]byte
		if p.MM.CopyOut(t.clearTID, z[:]) == nil {
			k.futexWake(p, t.clearTID, 1, ^uint32(0), false)
		}
	}
	k.mu.Lock()
	delete(k.threads, t.TID)
	k.mu.Unlock()
	p.mu.Lock()
	delete(p.threads, t.TID)
	last := len(p.threads) == 0
	if !p.exiting {
		p.status = code << 8
	}
	p.mu.Unlock()
	if last {
		p.exit()
	}
}

// exitGroup kills all threads of the process.
func (p *Process) exitGroup(status int, signaled bool) {
	p.mu.Lock()
	if p.exiting {
		p.mu.Unlock()
		return
	}
	p.exiting = true
	if signaled {
		p.status = status
	} else {
		p.status = status << 8
	}
	ts := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		ts = append(ts, t)
	}
	p.mu.Unlock()
	for _, t := range ts {
		t.kill.Store(true)
		t.interrupt()
	}
}

// exit runs when the last thread is gone.
func (p *Process) exit() {
	k := p.k
	p.FDs.Release()
	p.detachAllShm()
	p.stopTimers()
	if !p.mmShared {
		p.MM.Release()
		k.freeASID(p.MM.ASID)
	}
	if p.itimer != nil {
		p.itimer.Stop()
	}
	if p.vforkDone != nil {
		close(p.vforkDone)
		p.vforkDone = nil
	}
	// Reparent children to init.
	k.mu.Lock()
	initp := k.init
	k.mu.Unlock()
	p.mu.Lock()
	kids := p.children
	p.children = map[int]*Process{}
	p.mu.Unlock()
	if initp != nil && initp != p {
		initp.mu.Lock()
		for pid, c := range kids {
			c.mu.Lock()
			c.parent = initp
			z := c.zombie
			c.mu.Unlock()
			initp.children[pid] = c
			_ = z
		}
		initp.mu.Unlock()
		initp.childEv.Notify()
	}
	p.mu.Lock()
	p.zombie = true
	parent := p.parent
	status := p.status
	p.mu.Unlock()
	close(p.Done)
	if p == initp {
		// Container ends: kill everything else.
		k.mu.Lock()
		procs := make([]*Process, 0, len(k.procs))
		for _, q := range k.procs {
			if q != p {
				procs = append(procs, q)
			}
		}
		k.mu.Unlock()
		for _, q := range procs {
			q.exitGroup(SIGKILL, true)
		}
		if status&0x7f != 0 {
			k.exit = 128 + status&0x7f
		} else {
			k.exit = status >> 8 & 0xff
		}
		close(k.done)
		return
	}
	if parent != nil {
		code := int32(1) // CLD_EXITED
		st := int32(status >> 8 & 0xff)
		if status&0x7f != 0 {
			code = 2 // CLD_KILLED
			st = int32(status & 0x7f)
		}
		parent.Sig.mu.Lock()
		act := parent.Sig.act[SIGCHLD-1]
		parent.Sig.mu.Unlock()
		if p.exitSignal == SIGCHLD && (act.Handler == sigIgn || act.Flags&SA_NOCLDWAIT != 0) {
			p.reap()
		} else if p.exitSignal != 0 {
			parent.signal(SigInfo{Signo: p.exitSignal, Code: code, PID: int32(p.PID), UID: p.Creds.UID, Status: st})
		}
		parent.childEv.Notify()
	} else {
		p.reap()
	}
}

func (p *Process) reap() {
	k := p.k
	p.mu.Lock()
	p.reaped = true
	parent := p.parent
	p.mu.Unlock()
	if parent != nil {
		parent.mu.Lock()
		delete(parent.children, p.PID)
		parent.mu.Unlock()
	}
	k.mu.Lock()
	delete(k.procs, p.PID)
	k.mu.Unlock()
}

// interrupt wakes the thread from a blocking syscall or kicks it out of the guest.
func (t *Thread) interrupt() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
	if t.inGuest.Load() && t.vcpu != nil {
		t.vcpu.Cancel()
	}
}

// Interrupted reports whether the thread should abandon a blocking call.
func (t *Thread) Interrupted() bool {
	return t.kill.Load() || t.signalPending()
}

// Block waits on any of chans or a wake. It returns EINTR if a signal
// arrived, nil if a channel fired, ETIMEDOUT on timeout (<0 = forever).
func (t *Thread) Block(ch <-chan struct{}, timeout time.Duration) error {
	if t.Interrupted() {
		return EINTR
	}
	var tc <-chan time.Time
	if timeout >= 0 {
		tm := time.NewTimer(timeout)
		defer tm.Stop()
		tc = tm.C
	}
	select {
	case <-ch:
		return nil
	case <-t.wake:
		if t.Interrupted() {
			return EINTR
		}
		return nil
	case <-tc:
		return ETIMEDOUT
	}
}

// Unsupported records an unimplemented feature once.
func (k *Kernel) Unsupported(what string) {
	if _, loaded := k.unsupported.LoadOrStore(what, true); !loaded && k.Trace != nil {
		fmt.Fprintf(k.Trace, "tct: unsupported: %s\n", what)
	}
}

// UnsupportedList returns recorded unsupported features.
func (k *Kernel) UnsupportedList() []string {
	var out []string
	k.unsupported.Range(func(key, _ any) bool {
		out = append(out, key.(string))
		return true
	})
	return out
}

const NL = "\n"

// kickOthers forces other threads running on as out of the guest so they
// invalidate their TLBs before resuming.
func (p *Process) kickOthers(self *Thread, as *mm.AddressSpace) {
	k := p.k
	k.mu.Lock()
	var ts []*Thread
	for _, t := range k.threads {
		if t != self && t.P.MM == as && t.inGuest.Load() {
			ts = append(ts, t)
		}
	}
	k.mu.Unlock()
	// Wait until each one has really left the guest; cancel is retried
	// because a cancel issued just before WHvRunVirtualProcessor may be lost.
	for _, t := range ts {
		for i := 0; t.inGuest.Load(); i++ {
			if t.vcpu != nil {
				t.vcpu.Cancel()
			}
			if i > 0 {
				time.Sleep(20 * time.Microsecond)
			}
		}
	}
}

// ExitCode returns the shell-style exit code of an exited process.
func (p *Process) ExitCode() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.status&0x7f != 0 {
		return 128 + p.status&0x7f
	}
	return p.status >> 8 & 0xff
}

// Running reports whether the container's init is still alive.
func (k *Kernel) Running() bool {
	select {
	case <-k.done:
		return false
	default:
		return true
	}
}

// Done is closed when the container's init exits.
func (k *Kernel) Done() <-chan struct{} { return k.done }

// Kill terminates every process (container stop).
func (k *Kernel) Kill() {
	k.mu.Lock()
	ps := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		ps = append(ps, p)
	}
	k.mu.Unlock()
	for _, p := range ps {
		p.exitGroup(SIGKILL, true)
	}
}

// Processes returns a snapshot for docker top/ps.
func (k *Kernel) Processes() []ProcInfo {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []ProcInfo
	for _, p := range k.procs {
		ppid := 0
		if p.parent != nil {
			ppid = p.parent.PID
		}
		out = append(out, ProcInfo{PID: p.PID, PPID: ppid, UID: p.Creds.UID, Cmd: strings.Join(p.Argv, " ")})
	}
	return out
}

type ProcInfo struct {
	PID, PPID int
	UID       uint32
	Cmd       string
}

var alwaysFlush = os.Getenv("TCT_ALWAYS_FLUSH") != ""
