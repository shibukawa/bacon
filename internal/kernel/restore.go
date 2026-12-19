package kernel

import (
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/winevent"
)

// Checkpoint is a checkpoint file opened for restoring (see checkpoint.go).
type Checkpoint struct {
	r               io.ReaderAt
	ramOff, blobOff int64
	ramLen          int64
	img             *ckImage
}

// OpenCheckpoint reads the records of a checkpoint of size bytes.
func OpenCheckpoint(r io.ReaderAt, size int64) (*Checkpoint, error) {
	var tr [32]byte
	if size < ckHeader+int64(len(tr)) {
		return nil, errors.New("kernel: not a checkpoint")
	}
	if _, err := r.ReadAt(tr[:], size-int64(len(tr))); err != nil {
		return nil, err
	}
	if string(tr[24:]) != ckMagic {
		return nil, errors.New("kernel: not a checkpoint")
	}
	le := binary.LittleEndian
	ramLen, blobLen, gobLen := int64(le.Uint64(tr[0:])), int64(le.Uint64(tr[8:])), int64(le.Uint64(tr[16:]))
	c := &Checkpoint{r: r, ramOff: ckHeader, ramLen: ramLen}
	c.blobOff = c.ramOff + ramLen
	gobOff := c.blobOff + blobLen
	if gobOff+gobLen+int64(len(tr)) != size {
		return nil, errors.New("kernel: truncated checkpoint")
	}
	c.img = &ckImage{}
	if err := gob.NewDecoder(io.NewSectionReader(r, gobOff, gobLen)).Decode(c.img); err != nil {
		return nil, fmt.Errorf("kernel: checkpoint records: %w", err)
	}
	if c.img.Version != ckVersion {
		return nil, fmt.Errorf("kernel: checkpoint version %d, want %d", c.img.Version, ckVersion)
	}
	return c, nil
}

// RAM and VCPUs are the machine configuration the checkpoint needs.
func (c *Checkpoint) RAM() uint64   { return c.img.RAM }
func (c *Checkpoint) VCPUs() uint32 { return c.img.VCPUs }

// RestoreOptions configures Checkpoint.Restore.
type RestoreOptions struct {
	// Machine is new, with the checkpoint's RAM and VCPUs.
	Machine *vm.Machine
	// Layers opens the image layer files by the names given at checkpoint.
	Layers map[string]io.ReaderAt
	// Publish maps container TCP ports to the host addresses to listen on.
	Publish map[uint16]string
	// PublishUDP does the same for UDP ports.
	PublishUDP map[uint16]string
	// Network has the addresses of the copy; nil: those of the checkpoint. Its
	// sockets change with them.
	Network *NetworkSpec
	// Outputs are the streams for OutputStdout and OutputStderr.
	Outputs map[int]io.Writer
	Trace   io.Writer
	Events  winevent.Container
}

// Restored is a kernel built from a checkpoint; Start runs it.
type Restored struct {
	K    *Kernel
	Init *Process
	TTY  *TTY // the container's terminal, if it had one
	l    *restorer
}

// Restore builds the checkpointed kernel on o.Machine. It does not run yet.
func (c *Checkpoint) Restore(o RestoreOptions) (_ *Restored, err error) {
	if o.Machine.Mem.Size != c.img.RAM || o.Machine.NumVP() != c.img.VCPUs {
		return nil, errors.New("kernel: restore needs a machine configured like the checkpointed one")
	}
	moved, err := o.Machine.Load(io.NewSectionReader(c.r, c.ramOff, c.ramLen), c.img.Mem)
	if err != nil {
		return nil, err
	}
	l := newRestorer(c, o, moved)
	defer recoverSave(&err)
	l.kernel()
	return &Restored{K: l.k, Init: l.k.init, TTY: l.tty(c.img.MainTTY), l: l}, nil
}

// Start launches the restored kernel: its background work, then its threads.
func (r *Restored) Start() {
	for _, f := range r.l.post {
		f()
	}
	r.l.releaseShared()
	for _, t := range r.l.threads {
		if t != nil {
			r.K.startThread(t)
		}
	}
}

type restorer struct {
	c     *Checkpoint
	img   *ckImage
	o     RestoreOptions
	k     *Kernel
	mem   *vm.PhysMem
	fs    *vfs.Loader
	moved map[uint64]uint64
	newIP map[netip.Addr]netip.Addr // by address in the checkpoint, if the copy has others

	procs   []*Process
	threads []*Thread
	files   []*File
	fdts    []*FDTable
	fsctx   []*FSContext
	sighs   []*SigHand
	mms     []*mm.AddressSpace
	objs    []*mm.SharedObject
	pipes   []*pipe
	socks   []*socket
	ttys    []*TTY
	shms    []*shmSeg
	mqs     []*mqueue
	filters map[int]*seccompFilter // made when needed

	post []func()
}

func newRestorer(c *Checkpoint, o RestoreOptions, moved map[uint64]uint64) *restorer {
	img := c.img
	l := &restorer{
		c: c, img: img, o: o, mem: o.Machine.Mem, moved: moved,
		procs: make([]*Process, len(img.Procs)), threads: make([]*Thread, len(img.Threads)),
		files: make([]*File, len(img.Files)), fdts: make([]*FDTable, len(img.FDTables)),
		fsctx: make([]*FSContext, len(img.FSContexts)), sighs: make([]*SigHand, len(img.SigHands)),
		mms: make([]*mm.AddressSpace, len(img.MMs)), objs: make([]*mm.SharedObject, len(img.Shared)),
		pipes: make([]*pipe, len(img.Pipes)), socks: make([]*socket, len(img.Sockets)),
		ttys: make([]*TTY, len(img.TTYs)), shms: make([]*shmSeg, len(img.Shm)),
		mqs: make([]*mqueue, len(img.Mqueues)),
	}
	l.fs = &vfs.Loader{
		Img: img.FS, Layers: o.Layers,
		Blob: func(off, n int64) ([]byte, error) {
			b := make([]byte, n)
			_, err := c.r.ReadAt(b, c.blobOff+off)
			return b, err
		},
		Ext: func(id int) *vfs.Inode {
			switch id {
			case 2:
				return l.k.mqRoot
			case 3:
				return l.k.cgroupRoot
			}
			return l.k.procRoot
		},
	}
	return l
}

func (l *restorer) fail(format string, args ...any) {
	panic(errSave{fmt.Errorf("kernel: restore: "+format, args...)})
}

func (l *restorer) ino(id int) *vfs.Inode {
	n, err := l.fs.Inode(id)
	if err != nil {
		l.fail("%v", err)
	}
	return n
}

func (l *restorer) out(id int) io.Writer {
	if w := l.o.Outputs[id]; w != nil {
		return w
	}
	return io.Discard
}

func (l *restorer) kernel() {
	img := l.img
	k := &Kernel{
		M: l.o.Machine, Hostname: img.Hostname, Trace: l.o.Trace, Events: l.o.Events, Boot: img.Boot, bootID: randomUUID(),
		procs: map[int]*Process{}, threads: map[int]*Thread{}, nextID: img.NextID, asids: img.ASIDs,
		done: make(chan struct{}),
	}
	k.fz.cond.L = &k.fz.mu
	l.k = k
	k.procRoot = k.procDir()
	k.mqRoot, k.cgroupRoot = k.mqueueDir(), k.cgroupDir()
	k.CPU = img.CPU
	k.gov.periods, k.gov.throttled, k.gov.throttledTime = img.CPUStat.Periods, img.CPUStat.Throttled, img.CPUStat.ThrottledTime
	l.post = append(l.post, func() { k.restoreClock(img.Clock) })
	k.Net = l.net(img.Net)
	k.Root = l.ino(img.Root)
	k.ptys.dir, k.ptys.ttys = l.ino(img.Pts), make(map[int]*TTY, len(img.Ptys))
	for i, t := range img.Ptys {
		k.ptys.ttys[i] = l.tty(t)
	}
	k.watches.cookie = img.Cookie
	for i := range img.Threads {
		t := l.thread(i + 1)
		k.threads[t.TID] = t
	}
	for i := range img.Procs {
		p := l.proc(i + 1)
		if !img.Procs[i].Reaped {
			k.procs[p.PID] = p
		}
	}
	k.init = l.proc(img.Init)
	if img.IPC != nil {
		k.ipcs = l.ipc(img.IPC)
	}
	if len(img.SharedObjs) > 0 {
		k.sharedObjs = map[*vfs.Inode]*mm.SharedObject{}
		for n, o := range img.SharedObjs {
			k.sharedObjs[l.ino(n)] = l.shared(o)
		}
	}
	for _, u := range img.Unsupp {
		k.unsupported.Store(u, true)
	}
	for n, p := range img.InodePipe {
		l.ino(n).Pipe = l.pipe(p)
	}
	for n, s := range img.InodeSock {
		l.ino(n).Socket = l.sock(s)
	}
	for _, r := range img.Locks {
		l.lock(r)
	}
	for i, f := range l.files {
		if f != nil {
			f.refs.Store(img.Files[i].Refs)
		}
	}
	// Threads of a process that was dying keep dying.
	for _, p := range l.procs {
		if p != nil && p.exiting {
			for _, t := range p.threads {
				t.kill.Store(true)
			}
		}
	}
}

func (l *restorer) lock(r ckLock) {
	n := l.ino(r.Inode)
	il, _ := n.Locks.(*inodeLocks)
	if il == nil {
		il = &inodeLocks{host: n.HostLock()}
		n.Locks = il
		if il.host != nil {
			// Before the threads run: see inodeLocks.retake.
			l.post = append(l.post, func() {
				il.mu.Lock()
				il.retake()
				il.mu.Unlock()
			})
		}
	}
	if r.Flock {
		f := l.file(r.File)
		f.locked.Store(true)
		il.flocks = append(il.flocks, flockHold{f, r.Write})
		return
	}
	rl := rangeLock{write: r.Write, start: r.Start, end: r.End, pid: r.PID}
	if r.File != 0 {
		f := l.file(r.File)
		f.locked.Store(true)
		rl.owner = f
	} else {
		t := l.fdTable(r.FDs, false)
		t.locked.Store(true)
		rl.owner = t
	}
	il.ranges = append(il.ranges, rl)
}

func (q *sigQueue) load(r ckSigQ) {
	q.mask, q.info = r.Mask, r.Info
}

func (l *restorer) thread(id int) *Thread {
	if id == 0 {
		return nil
	}
	if t := l.threads[id-1]; t != nil {
		return t
	}
	r := &l.img.Threads[id-1]
	t := &Thread{
		TID: r.TID, wake: make(chan struct{}, 1), savedMask: r.SavedMask, hasSaved: r.HasSaved,
		altSP: r.AltSP, altSize: r.AltSize, altFlags: r.AltFlags, clearTID: r.ClearTID, robust: r.Robust,
		start: r.Regs, name: r.Name,
	}
	t.sigmask.Store(r.Sigmask)
	t.pdeathSig.Store(int32(r.PdeathSig))
	if r.Affinity != nil {
		a := r.Affinity
		t.affinity.Store(&a)
	}
	if r.SeccompMode != 0 {
		t.seccomp.Store(&seccompState{mode: r.SeccompMode, filter: l.seccomp(r.Seccomp)})
	}
	t.pending.load(r.Pending)
	l.threads[id-1] = t
	t.P = l.proc(r.P)
	if r.VforkChild != 0 {
		t.vforkWait = l.proc(r.VforkChild)
	}
	return t
}

func (l *restorer) proc(id int) *Process {
	if id == 0 {
		return nil
	}
	if p := l.procs[id-1]; p != nil {
		return p
	}
	r := &l.img.Procs[id-1]
	p := &Process{
		k: l.k, PID: r.PID, PGID: r.PGID, SID: r.SID, Creds: r.Creds.creds(),
		Exe: r.Exe, Argv: r.Argv, Envp: r.Envp, Auxv: r.Auxv, Comm: r.Comm, ran: r.Ran,
		exiting: r.Exiting, zombie: r.Zombie, reaped: r.Reaped, status: r.Status,
		rlimits: r.Rlimits, start: r.Start, Done: make(chan struct{}), mmShared: r.MMShared,
		exitSignal: r.ExitSignal, personality: r.Personality,
		threads: map[int]*Thread{}, children: map[int]*Process{},
		stopReport: r.StopReport, contReport: r.ContReport,
		parentTID: r.ParentTID, subreaper: r.Subreaper, adoptOff: r.AdoptOff,
	}
	if p.rlimits == nil {
		p.rlimits = map[int][2]uint64{}
	}
	l.procs[id-1] = p
	p.cpuGone, p.cpuKids = cpuTimes{user: r.CPU[0], sys: r.CPU[1]}, cpuTimes{user: r.KidsCPU[0], sys: r.KidsCPU[1]}
	p.sharedPending.load(r.SharedPending)
	if p.zombie {
		close(p.Done)
	}
	if r.Vfork {
		p.vforkDone = make(chan struct{})
	}
	if r.Stopped {
		p.stopCh = make(chan struct{})
		p.stoppedFlag.Store(true)
	}
	p.parent = l.proc(r.Parent)
	p.ctty.Store(l.tty(r.Ctty))
	for _, t := range r.Threads {
		nt := l.thread(t)
		p.threads[nt.TID] = nt
	}
	for _, c := range r.Children {
		nc := l.proc(c)
		p.children[nc.PID] = nc
	}
	if p.MM = l.mm(r.MM); p.MM != nil && !p.mmShared {
		p.setMM(p.MM)
	}
	p.FDs = l.fdTable(r.FDs, len(r.Threads) > 0)
	p.FS = l.fsContext(r.FS)
	p.Sig = l.sigHand(r.Sig)
	if len(r.ShmAtt) > 0 {
		p.shmAtt = make(map[uint64]*shmSeg, len(r.ShmAtt))
		for a, s := range r.ShmAtt {
			p.shmAtt[a] = l.shm(s)
		}
	}
	if r.Timers != nil {
		p.timers = l.timerTable(r.Timers, p)
	}
	for i, it := range r.CPUItimers {
		if it[0] > 0 && len(r.Threads) > 0 {
			which := ITIMER_VIRTUAL + i
			l.post = append(l.post, func() { p.setItimer(which, it[0], it[1]) })
		}
	}
	if r.ItimerLeft > 0 && len(r.Threads) > 0 {
		left, ival := r.ItimerLeft, r.ItimerIval
		l.post = append(l.post, func() {
			p.mu.Lock()
			p.armItimerLocked(left, ival)
			p.mu.Unlock()
		})
	}
	return p
}

func (l *restorer) fdTable(id int, live bool) *FDTable {
	if id == 0 {
		return nil
	}
	t := l.fdts[id-1]
	if t == nil {
		t = &FDTable{fds: map[int]fdEntry{}}
		l.fdts[id-1] = t
		for fd, e := range l.img.FDTables[id-1].FDs {
			t.fds[fd] = fdEntry{l.file(e.File), e.CloExec}
		}
	}
	if live {
		t.refs.Add(1) // only processes that have not exited hold one
	}
	return t
}

func (l *restorer) fsContext(id int) *FSContext {
	if id == 0 {
		return nil
	}
	if f := l.fsctx[id-1]; f != nil {
		return f
	}
	r := l.img.FSContexts[id-1]
	f := &FSContext{Umask: r.Umask}
	l.fsctx[id-1] = f
	f.Root, f.Cwd = l.ino(r.Root), l.ino(r.Cwd)
	return f
}

func (l *restorer) sigHand(id int) *SigHand {
	if id == 0 {
		return nil
	}
	if h := l.sighs[id-1]; h != nil {
		return h
	}
	h := &SigHand{act: l.img.SigHands[id-1].Act}
	l.sighs[id-1] = h
	return h
}

func (l *restorer) timerTable(r *ckTimerTab, p *Process) *timerTable {
	t := &timerTable{timers: map[int]*posixTimer{}, next: r.Next}
	for _, ct := range r.Timers {
		pt := &posixTimer{
			id: ct.ID, p: p, clock: ct.Clock, signo: ct.Signo, notify: ct.Notify, tid: ct.TID,
			value: ct.Value, interval: ct.Interval, overrun: ct.Overrun, armed: ct.Armed,
		}
		t.timers[ct.ID] = pt
		if ct.CPU {
			l.post = append(l.post, func() {
				k := l.k
				th, q := k.threads[ct.CPUTID], k.procs[ct.CPUPID]
				if th == nil && q == nil {
					// What it counted is gone: it never fires again.
					th = &Thread{TID: ct.CPUTID, P: p}
					th.exited.Store(true)
				}
				pt.onCPU(th, q, ct.CPUUser)
				if pt.armed {
					pt.cpu.set(max(ct.Left, 1), pt.interval)
				}
			})
			continue
		}
		if pt.armed {
			left := ct.Left
			l.post = append(l.post, func() {
				pt.mu.Lock()
				pt.next = monotonicAfter(left)
				pt.timer = time.AfterFunc(left, pt.fire)
				pt.mu.Unlock()
			})
		}
	}
	return t
}

func (l *restorer) mm(id int) *mm.AddressSpace {
	if id == 0 {
		return nil
	}
	if as := l.mms[id-1]; as != nil {
		return as
	}
	// Mark it in progress: shared objects do not refer back to it.
	img := l.img.MMs[id-1]
	as := mm.Import(l.mem, img, l.moved,
		func(n int) mm.Backing { return inodeReader{l.k, l.ino(n)} },
		func(n int) *mm.SharedObject { return l.shared(n) })
	l.mms[id-1] = as
	if va, n := img.Native[0], img.Native[1]; n != 0 {
		l.k.translateAgain(as, va, n, img.NativeGo)
	}
	return as
}

func (l *restorer) shared(id int) *mm.SharedObject {
	if id == 0 {
		return nil
	}
	if o := l.objs[id-1]; o != nil {
		return o
	}
	r := l.img.Shared[id-1]
	var file mm.Backing
	if r.File != 0 {
		file = fileReader{l.ino(r.File)}
	}
	var w mm.FileWriter
	if r.Writer != 0 {
		d, err := l.fs.Data(r.Writer)
		if err != nil {
			l.fail("%v", err)
		}
		if w, _ = d.(mm.FileWriter); w == nil {
			l.fail("shared mapping written to %T", d)
		}
	}
	o := mm.ImportShared(l.mem, r.Img, file, w)
	l.objs[id-1] = o
	return o
}

// releaseShared leaves the shared objects to those who use them: mappings hold
// theirs already, the owners take over the restorer's hold.
func (l *restorer) releaseShared() {
	owned := map[int]bool{}
	for _, id := range l.img.SharedObjs {
		owned[id] = true
	}
	for i, s := range l.shms {
		if s != nil {
			owned[l.img.Shm[i].Obj] = true
		}
	}
	for i, o := range l.objs {
		if o != nil && !owned[i+1] {
			o.Release()
		}
	}
}

func (l *restorer) ipc(r *ckIPC) *ipcState {
	st := &ipcState{shm: map[int]*shmSeg{}, sem: map[int]*semSet{}, msg: map[int]*msgQueue{}, nextID: r.NextID}
	for _, q := range r.Msg {
		mq := &msgQueue{id: q.ID, key: int32(q.Key), mode: q.Mode, uid: q.UID, gid: q.GID, cuid: q.CUID, cgid: q.CGID,
			qbytes: q.QBytes, lspid: q.LSPID, lrpid: q.LRPID, stime: q.Stime, rtime: q.Rtime, ctime: q.Ctime}
		for i, typ := range q.Types {
			mq.msgs = append(mq.msgs, sysvMsg{typ: typ, data: q.Texts[i]})
			mq.bytes += len(q.Texts[i])
		}
		st.msg[q.ID] = mq
	}
	if len(r.MQ) > 0 {
		st.mq = make(map[string]*mqueue, len(r.MQ))
		for n, id := range r.MQ {
			st.mq[n] = l.mqueue(id)
		}
	}
	for id, s := range r.Shm {
		st.shm[id] = l.shm(s)
	}
	for _, s := range r.Sem {
		st.sem[s.ID] = &semSet{
			id: s.ID, key: int32(s.Key), vals: s.Vals, pids: s.PIDs, mode: s.Mode, uid: s.UID, gid: s.GID,
			ctime: s.Ctime, otime: s.Otime, removed: s.Removed,
		}
	}
	return st
}

func (l *restorer) mqueue(id int) *mqueue {
	if q := l.mqs[id-1]; q != nil {
		return q
	}
	r := l.img.Mqueues[id-1]
	q := &mqueue{name: r.Name, mode: r.Mode, uid: r.UID, gid: r.GID, maxmsg: r.MaxMsg, msgsize: r.MsgSize,
		notifySig: r.NotifySig, notifyValue: r.NotifyValue, notifyHow: r.NotifyHow}
	l.mqs[id-1] = q
	for i, p := range r.Prios {
		q.msgs = append(q.msgs, mqMsg{prio: p, data: r.Texts[i]})
		q.bytes += len(r.Texts[i])
	}
	if r.NotifyP != 0 {
		q.notifyP = l.proc(r.NotifyP)
	}
	if r.NotifySock != 0 {
		q.notifySock, q.notifyKey = l.file(r.NotifySock), r.NotifyKey
	}
	return q
}

func (l *restorer) shm(id int) *shmSeg {
	if s := l.shms[id-1]; s != nil {
		return s
	}
	r := l.img.Shm[id-1]
	s := &shmSeg{
		id: r.ID, key: r.Key, size: r.Size, mode: r.Mode, uid: r.UID, gid: r.GID,
		cuid: r.CUID, cgid: r.CGID, cpid: r.CPID, lpid: r.LPID, nattch: r.Nattch, removed: r.Removed,
		atime: r.Atime, dtime: r.Dtime, ctime: r.Ctime,
	}
	l.shms[id-1] = s
	s.obj = l.shared(r.Obj)
	return s
}

func (l *restorer) file(id int) *File {
	if id == 0 {
		return nil
	}
	if f := l.files[id-1]; f != nil {
		return f
	}
	r := &l.img.Files[id-1]
	f := &File{Path: r.Path, Off: r.Off, dirNames: r.DirNames}
	f.flags.Store(r.Flags)
	l.files[id-1] = f
	f.Inode = l.ino(r.Inode)
	if r.Notify {
		f.k, f.at = l.k, dirEntry{l.ino(r.AtDir), r.AtName}
	}
	f.Ops = l.ops(f, &r.Ops)
	return f
}

func (l *restorer) ops(f *File, r *ckOps) FileOps {
	switch r.Kind {
	case okReg:
		o := &regFile{ino: l.ino(r.Ino)}
		if r.Open {
			rel, err := o.ino.Open(f.Writable())
			if err != nil {
				l.fail("reopen %s: %v", f.Path, err)
			}
			o.release = rel
		}
		return o
	case okGen:
		return &genFile{ino: l.ino(r.Ino), data: r.Data}
	case okDir:
		return &dirFile{ino: l.ino(r.Ino)}
	case okPath:
		return &pathFile{ino: l.ino(r.Ino)}
	case okDev:
		return devFile{l.ops(f, r.Inner), l.ino(r.Ino)}
	case okNull:
		return devNull{}
	case okZero:
		return devZero{}
	case okFull:
		return devFull{}
	case okRandom:
		return devRandom{}
	case okInotify:
		return l.inotify(r.Inotify)
	case okPipe:
		p := l.pipe(r.Pipe)
		if r.Write {
			p.writers++
		} else {
			p.readers++
		}
		return &pipeEnd{p: p, write: r.Write, ino: l.ino(r.Ino)}
	case okFifoRW:
		p := l.pipe(r.Pipe)
		p.readers++
		p.writers++
		return &rdwrFifo{pipeEnd{p: p, ino: l.ino(r.Ino)}}
	case okSocket:
		return l.sock(r.Socket)
	case okMqueue:
		return &mqFile{mq: l.mqueue(r.Mqueue)}
	case okNetlink:
		return &netlinkSock{proto: r.Netlink.Proto, resp: r.Netlink.Resp, pid: r.Netlink.PID}
	case okEpoll:
		e := &epollFile{items: map[*File]map[int]*epollItem{}, kick: make(chan struct{}, 1)}
		for _, x := range r.Epoll {
			nf := l.file(x.File)
			m := e.items[nf]
			if m == nil {
				m = map[int]*epollItem{}
				e.items[nf] = m
				nf.addWatcher(e)
			}
			it := &epollItem{f: nf, fd: x.FD, events: x.Events, data: x.Data, disabled: x.Disabled,
				lastRev: x.LastRev, ch: make(chan struct{}, 1), done: make(chan struct{})}
			if x.EdgePending {
				it.ch <- struct{}{}
			}
			m[it.fd] = it
			l.post = append(l.post, func() { e.watch(it) })
		}
		return e
	case okEvent:
		return &eventFD{count: r.Count, semaphore: r.Sem}
	case okTimer:
		t := r.Timer
		o := &timerFD{clock: t.Clock, interval: t.Interval, expired: t.Expired}
		if t.Armed {
			left := t.Left
			l.post = append(l.post, func() {
				o.mu.Lock()
				o.next = monotonicAfter(left)
				o.timer = time.AfterFunc(left, o.fire)
				o.mu.Unlock()
			})
		}
		return o
	case okSignal:
		o := &signalFD{mask: r.Mask, stop: make(chan struct{})}
		o.p = l.proc(r.P)
		l.post = append(l.post, o.poll)
		return o
	case okTTY:
		t := l.tty(r.TTY)
		t.slaves++
		return &ttyFile{tty: t}
	case okPtmx:
		return &ptmxFile{tty: l.tty(r.TTY)}
	case okInput:
		o := &hostInput{buf: r.Data, eof: r.EOF}
		if !o.eof {
			// Nothing is attached to the copy's input.
			l.post = append(l.post, func() { o.feed(doneReader{l.k.done}) })
		}
		return o
	case okOutput:
		return &hostOutput{w: l.out(r.Output)}
	case okPidfd:
		return l.pidfd(r.Pidfd)
	}
	l.fail("unknown file kind %d (%s)", r.Kind, f.Path)
	return nil
}

func (l *restorer) pidfd(r *ckPidfd) *pidFD {
	o := &pidFD{p: l.proc(r.P)}
	if o.p == nil {
		o.p = &Process{k: l.k, PID: r.PID, zombie: true, reaped: true, Done: make(chan struct{})}
		close(o.p.Done)
	}
	if r.TID != 0 {
		// The thread, if it is still there, else one that has exited.
		o.t = &Thread{TID: r.TID, P: o.p}
		o.t.exited.Store(true)
		l.post = append(l.post, func() { // once the process has its threads
			if t := o.p.threads[r.TID]; t != nil {
				o.t = t
			}
		})
	}
	return o
}

// doneReader blocks until the kernel is done, then reports EOF.
type doneReader struct{ done <-chan struct{} }

func (r doneReader) Read([]byte) (int, error) {
	<-r.done
	return 0, io.EOF
}

func (l *restorer) pipe(id int) *pipe {
	if p := l.pipes[id-1]; p != nil {
		return p
	}
	r := l.img.Pipes[id-1]
	// Reader and writer counts are rebuilt from the ends restored: an end
	// counted by an open(2) that the copy runs again is not counted twice.
	p := &pipe{buf: r.Buf, id: r.ID}
	l.pipes[id-1] = p
	return p
}

func (l *restorer) inotify(r *ckInotify) *inotifyFile {
	in := &inotifyFile{k: l.k, watches: map[int32]*inotifyWatch{}, lastWD: r.LastWD}
	for _, e := range r.Queue {
		in.queue = append(in.queue, inotifyEvent{e.WD, e.Mask, e.Cookie, e.Name})
	}
	for _, w := range r.Watches {
		l.k.watches.insert(&inotifyWatch{in: in, wd: w.WD, ino: l.ino(w.Ino), mask: w.Mask})
	}
	return in
}

func (l *restorer) tty(id int) *TTY {
	if id == 0 {
		return nil
	}
	if t := l.ttys[id-1]; t != nil {
		return t
	}
	r := l.img.TTYs[id-1]
	t := &TTY{
		k: l.k, index: r.Index, pty: r.Pty, locked: r.Locked, slaveClosed: r.SlaveClosed, outBuf: r.OutBuf, out: l.out(r.Output),
		tio:    termios{iflag: r.Iflag, oflag: r.Oflag, cflag: r.Cflag, lflag: r.Lflag, line: r.Line, cc: r.CC},
		cooked: r.Cooked, line: r.LineBuf, eofs: r.EOFs, hup: r.Hup, rows: r.Rows, cols: r.Cols, sid: r.SID, fg: r.FG,
	}
	l.ttys[id-1] = t
	t.ino = l.ino(r.Ino)
	if t.pty {
		return t // its other end is in the container
	}
	if t.owner = l.proc(r.Owner); t.owner != nil {
		l.post = append(l.post, func() { go l.k.ptys.release(t) })
	}
	l.post = append(l.post, func() { go t.pump(doneReader{l.k.done}) })
	return t
}

func (l *restorer) net(r *ckNet) *NetConfig {
	n := NewNetConfig()
	for p, a := range l.o.Publish {
		n.Publish[p] = a
	}
	for p, a := range l.o.PublishUDP {
		n.PublishUDP[p] = a
	}
	l.k.Net = n // sockets find the configuration through their kernel
	if r == nil {
		return n
	}
	if a, err := netip.ParseAddr(r.IP); err == nil {
		n.IP = a
	}
	if a, err := netip.ParseAddr(r.Gateway); err == nil {
		n.Gateway = a
	}
	if l.o.Network != nil {
		l.newIP = map[netip.Addr]netip.Addr{n.IP: l.o.Network.IP}
		for _, own := range ownAddrs(l.o.Network.Peers) {
			for _, old := range r.Own {
				if old.Masked() == own.Masked() {
					l.newIP[old.Addr()] = own.Addr()
				}
			}
		}
		n.IP = l.o.Network.IP
	}
	n.nextPort, n.Isolated = r.NextPort, r.Isolated
	for p, ls := range r.Listeners {
		for _, s := range ls {
			n.listeners[p] = append(n.listeners[p], l.sock(s))
		}
	}
	for p, s := range r.UDP {
		n.udp[p] = l.sock(s)
	}
	for p, s := range r.Abs {
		n.unixAbs[p] = l.sock(s)
	}
	return n
}

// addr is an address of a socket, with the new addresses of the container.
func (l *restorer) addr(r ckSockAddr) sockAddr {
	a := r.addr()
	if ip, ok := l.newIP[a.ap.Addr().Unmap()]; ok {
		if a.ap.Addr().Is4In6() {
			ip = netip.AddrFrom16(ip.As16())
		}
		a.ap = netip.AddrPortFrom(ip, a.ap.Port())
	}
	return a
}

func (l *restorer) sock(id int) *socket {
	if id == 0 {
		return nil
	}
	if s := l.socks[id-1]; s != nil {
		return s
	}
	r := &l.img.Sockets[id-1]
	s := &socket{
		k: l.k, family: r.Family, typ: r.Typ, proto: r.Proto, state: sockState(r.State),
		local: l.addr(r.Local), remote: l.addr(r.Remote),
		connErr: Errno(r.ConnErr), soErr: Errno(r.SoErr), shutRd: r.ShutRd, shutWr: r.ShutWr,
		opts: r.Opts, cred: r.Cred, peerCred: r.PeerCred, passCred: r.PassCred,
	}
	if r.Ino != 0 {
		s.ino.Store(r.Ino)
		sockIDs.reserve(r.Ino)
	}
	if s.opts == nil {
		s.opts = map[[2]int][]byte{}
	}
	s.rx = &streamBuf{q: &s.q, data: r.RxData, eof: r.RxEOF}
	l.socks[id-1] = s
	for _, a := range r.Anc {
		nr := rights{at: a.At, cred: a.Cred}
		for _, f := range a.Files {
			nr.files = append(nr.files, l.file(f))
		}
		s.rx.anc = append(s.rx.anc, nr)
	}
	for _, d := range r.Dgrams {
		nd := datagram{data: d.Data, from: d.From.addr(), cred: d.Cred}
		for _, f := range d.Anc {
			nd.anc = append(nd.anc, l.file(f))
		}
		s.dgrams = append(s.dgrams, nd)
		if s.records() {
			s.queued.Add(int64(len(d.Data)))
		}
	}
	s.peer = l.sock(r.Peer)
	for _, b := range r.Backlog {
		s.backlog = append(s.backlog, l.sock(b))
	}
	s.bound = l.ino(r.Bound)
	s.file = l.file(r.File)
	for _, g := range r.Groups {
		s.groups = append(s.groups, &mcastGroup{group: g.Group, iface: g.Iface, ifindex: g.Ifindex})
	}
	if len(s.groups) > 0 {
		l.post = append(l.post, func() {
			n := l.k.Net
			n.mu.Lock()
			if n.mcast == nil {
				n.mcast = map[netip.Addr]int{}
			}
			for _, g := range s.groups {
				n.mcast[g.group]++
			}
			n.mu.Unlock()
		})
	}
	if r.UDP {
		l.post = append(l.post, func() {
			s.mu.Lock()
			s.openUDP()
			s.mu.Unlock()
		})
	}
	if s.state == ssListening && s.family != AF_UNIX {
		l.post = append(l.post, func() {
			s.mu.Lock()
			s.publish(l.k.Net)
			s.mu.Unlock()
		})
	}
	return s
}
