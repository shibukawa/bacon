package kernel

// Checkpoints (container fork). Kernel.Checkpoint stops every guest thread
// at a safe point (freeze.go) and writes the container's state to a file:
// guest RAM, the contents of in-memory files, and records of the kernel's
// object graph (processes, threads, address spaces, open files, pipes,
// sockets, timers, System V IPC, the file system tree) that refer to each
// other by number. OpenCheckpoint and Checkpoint.Restore build a running
// kernel from it on a new machine, normally in another process: WHP lets
// only one partition per process have memory mapped. The copy continues
// where the source was, e.g. a database that was started and seeded once
// can be forked for every test.
//
// What does not carry over: connections to the host (published ports, host
// network) belong to the source; in the copy they appear reset. Published
// ports are listened on again at the addresses given for the copy. Standard
// input reads nothing; output goes to the streams the restore names. The
// GPU, sound and video devices and screens cannot be checkpointed.
//
// File layout:
//
//	"BACONCK1" | guest RAM | blobs | gob(ckImage) | trailer
//	trailer:  ramLen u64 | blobLen u64 | gobLen u64 | "BACONCK1"

import (
	"bufio"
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
)

const ckMagic = "BACONCK1"

// ckVersion changes whenever the records change incompatibly.
const ckVersion = 6

// Output streams of checkpointed host output (ckOps.Output).
const (
	OutputNone   = 0
	OutputStdout = 1
	OutputStderr = 2
)

// ---- records (references are index+1, 0 is nil) ----

type ckImage struct {
	Version  int
	RAM      uint64
	VCPUs    uint32
	Mem      *vm.MemImage
	FS       *vfs.Image
	Hostname string
	Boot     time.Time
	NextID   int
	Clock    ckClock
	Root     int         // inode
	Pts      int         // inode
	Ptys     map[int]int // N of /dev/pts/N -> TTY
	Cookie   uint32      // of inotify
	Init     int         // proc
	MainTTY  int

	Procs      []ckProc
	Threads    []ckThread
	Files      []ckFile
	FDTables   []ckFDTable
	FSContexts []ckFSContext
	SigHands   []ckSigHand
	MMs        []*mm.ASImage
	Shared     []ckShared
	Pipes      []ckPipe
	Sockets    []ckSocket
	TTYs       []ckTTY
	Shm        []ckShm
	IPC        *ckIPC
	Net        *ckNet
	SharedObjs map[int]int // inode -> shared object
	InodePipe  map[int]int // inode -> pipe (FIFOs)
	InodeSock  map[int]int // inode -> socket (bound unix sockets)
	Locks      []ckLock
	Unsupp     []string
	Seccomps   []ckSeccomp
	MQs        []ckMQ
	ShmFS      int // file system of /dev/shm
	Used       ckUsed
}

// ckLock is a file lock (locks.go). FDTable owns a POSIX lock, File the
// others.
type ckLock struct {
	Inode      int
	Kind       uint8
	FDTable    int
	File       int
	Write      bool
	Start, End int64
	PID        int
}

// ckClock is the arch-specific clock state (clock_*.go).
type ckClock struct {
	HBase, MonoBase, Mult uint64
	Shift                 uint32
	RealOff               int64
	VvarPA, VdsoPA        uint64
	Sigtramp              uint64
}

type ckSigQ struct {
	Mask uint64
	Info []SigInfo
}

type ckThread struct {
	TID                int
	P                  int
	Sigmask, SavedMask uint64
	HasSaved           bool
	Pending            ckSigQ
	AltSP, AltSize     uint64
	AltFlags           int
	ClearTID, Robust   uint64
	Regs               vm.Regs
	Kind               int
	VforkChild         int
	Name               string
	Seccomp            int
	Sched              ckSched
	CPU                [3]time.Duration // user, system, files
	Waiting            bool             // Left is what is left of the wait of the system call; -1: forever
	Left               time.Duration
}

type ckProc struct {
	PID, PGID, SID   int
	Parent           int
	Creds            ckCreds
	Exe              string
	Argv, Envp       []string
	Comm             string
	Ran              bool
	Exiting, Zombie  bool
	Reaped           bool
	Status           int
	ExitSignal       int
	Personality      uint32
	MMShared         bool
	Start            time.Time
	Rlimits          map[int][2]uint64
	CPU, KidsCPU     [3]time.Duration // user, system, files; CPU without the threads
	SharedPending    ckSigQ
	Threads          []int
	Children         []int
	MM, FDs, FS, Sig int
	Ctty             int
	ShmAtt           map[uint64]int
	Timers           *ckTimerTab
	ItimerLeft       time.Duration // > 0: armed
	ItimerIval       time.Duration
	Vfork            bool
	Stopped          bool
	StopReport       int
	ContReport       bool
	InitFor          int // see init.go
	DeathSig         int32
	Subreaper        bool
	Undumpable       bool
	Maker            int // thread
	Auxv             []byte
	StopSig          int32
	CPUItimers       [2]ckAlarm
}

// ckCreds adds what Creds does not export, which gob would leave out.
type ckCreds struct {
	IDs                                                  Creds
	Permitted, Effective, Inheritable, Bounding, Ambient CapSet
	Secure                                               uint32
	NoNewPrivs                                           bool
}

func credsRec(c Creds) ckCreds {
	c.Groups = append([]uint32(nil), c.Groups...)
	return ckCreds{c, c.permitted, c.effective, c.inheritable, c.bounding, c.ambient, c.secure, c.noNewPrivs}
}

func (r ckCreds) creds() Creds {
	c := r.IDs
	c.permitted, c.effective, c.inheritable, c.bounding, c.ambient = r.Permitted, r.Effective, r.Inheritable, r.Bounding, r.Ambient
	c.secure, c.noNewPrivs = r.Secure, r.NoNewPrivs
	return c
}

type ckTimerTab struct {
	Next   int
	Timers []ckTimer
}

type ckTimer struct {
	ID, Clock, Signo, Notify, TID int
	Value                         uint64
	Interval                      time.Duration
	Left                          time.Duration
	Overrun, Missed               int
	Armed                         bool
	OnCPU                         *ckAlarmClock // of a CPU clock; then Left is in CPU time
}

type ckFD struct {
	File    int
	CloExec bool
}

type ckFDTable struct{ FDs map[int]ckFD }

type ckFSContext struct {
	Root, Cwd int
	Umask     uint32
}

type ckSigHand struct{ Act [NSIG]SigAction }

type ckShared struct {
	Img    *mm.SOImage
	File   int // inode read from (fileReader), 0 = anonymous
	Writer int // vfs data written back to
}

type ckFile struct {
	Path     string
	Off      int64
	Flags    uint32
	DirNames []string
	Inode    int
	Notify   bool // reports inotify events, as AtName in AtDir
	AtDir    int
	AtName   string
	Refs     int32
	Ops      ckOps
}

// File kinds (ckOps.Kind).
const (
	okReg = iota + 1
	okGen
	okDir
	okPath
	okDev
	okNull
	okZero
	okFull
	okRandom
	okInotify
	okPipe
	okFifoRW
	okSocket
	okNetlink
	okEpoll
	okEvent
	okTimer
	okSignal
	okTTY
	okInput
	okOutput
	okPtmx
	okPidFD
	okMQ
	okMem
)

type ckOps struct {
	Kind    int
	Ino     int
	Open    bool // regFile: open on the host (release)
	Data    []byte
	Write   bool
	Pipe    int
	Socket  int
	Inner   *ckOps // devFile
	Netlink *ckNetlink
	Epoll   []ckEpollItem
	Count   uint64
	Sem     bool
	Timer   *ckTimerFD
	Mask    uint64
	P       int
	Thread  int // of a pidfd with PIDFD_THREAD, if the thread is alive
	DeadTID int // of one whose thread has exited
	TTY     int
	EOF     bool
	Output  int
	Inotify *ckInotify
	MQ      int
	MM      int
}

type ckInotify struct {
	LastWD  int32
	Watches []ckWatch
	Queue   []ckEvent
}

type ckWatch struct {
	WD   int32
	Ino  int
	Mask uint32
}

type ckEvent struct {
	WD           int32
	Mask, Cookie uint32
	Name         string
}

type ckNetlink struct {
	Proto int
	Resp  [][]byte
	PID   uint32
}

type ckEpollItem struct {
	File, FD    int
	Events      uint32
	Data        uint64
	Disabled    bool
	LastRev     uint32
	EdgePending bool
}

type ckTimerFD struct {
	Clock    int
	Interval time.Duration
	Left     time.Duration // armed if Armed
	Armed    bool
	Expired  uint64
}

type ckPipe struct {
	Buf   []byte
	ID    uint64
	Limit int
}

type ckSockAddr struct {
	Family int
	AP     string
	Path   string
	Raw    []byte
}

type ckRights struct {
	At    int
	Files []int
	Cred  *[3]uint32
}

type ckDgram struct {
	Data []byte
	From ckSockAddr
	Anc  []int
	Cred *[3]uint32
}

type ckSocket struct {
	Family, Typ, Proto int
	State              int
	Local, Remote      ckSockAddr
	ConnErr, SoErr     int
	ShutRd, ShutWr     bool
	Opts               map[[2]int][]byte
	Cred, PeerCred     [3]uint32
	PassCred           bool
	RxData             []byte
	RxEOF              bool
	Ino                uint64
	Anc                []ckRights
	Peer               int
	Backlog            []int
	Bound              int // inode
	File               int
	UDP                bool
	Dgrams             []ckDgram
	RxSizes            []int
	RcvTimeo, SndTimeo int64
	Groups             []netip.Addr
}

type ckTTY struct {
	Iflag, Oflag, Cflag, Lflag uint32
	Line                       byte
	CC                         [19]byte
	Cooked, LineBuf            []byte
	EOFs                       []int
	Hup                        bool
	Rows, Cols                 uint16
	SID, FG                    int
	Output                     int
	Index, Ino                 int
	Owner                      int // process whose exit ends a host terminal
	Pty, Locked, SlaveClosed   bool
	OutBuf                     []byte
}

type ckShm struct {
	ID                  int
	Key                 int32
	Size                uint64
	Obj                 int
	Mode, UID, GID      uint32
	CUID, CGID          uint32
	CPID, LPID          int32
	Nattch              int
	Removed             bool
	Atime, Dtime, Ctime time.Time
}

type ckSem struct {
	ID, Key      int
	Vals         []int
	PIDs         []int32
	Mode, UID    uint32
	GID          uint32
	Ctime, Otime time.Time
	Removed      bool
	Undo         map[int][]int // by process
}

type ckIPC struct {
	NextID int
	Shm    map[int]int // id -> ckShm
	Sem    []ckSem
	Msg    []ckMsgQueue
	MQ     map[string]int
}

type ckNet struct {
	IP, Gateway string
	Own         []netip.Prefix // all addresses
	Isolated    bool
	NextPort    uint16
	Listeners   map[uint16][]int
	UDP         map[uint16][]int
	Abs         map[string]int
}

func addrRec(a sockAddr) ckSockAddr {
	r := ckSockAddr{Family: a.family, Path: a.path, Raw: a.raw}
	if a.ap.IsValid() {
		r.AP = a.ap.String()
	}
	return r
}

func (r ckSockAddr) addr() sockAddr {
	a := sockAddr{family: r.Family, path: r.Path, raw: r.Raw}
	if r.AP != "" {
		a.ap, _ = netip.ParseAddrPort(r.AP)
	}
	return a
}

// ---- saving ----

// CheckpointOptions configures Kernel.Checkpoint.
type CheckpointOptions struct {
	// Upper maps the writable-layer directories of the container to those
	// of the copy; files there are copied while the container is stopped.
	Upper map[string]string
	// UpperAs maps those of the copy to where they will be when it is
	// restored, if they are moved before.
	UpperAs map[string]string
	// Layers names the image layer files (vfs.BlobData readers).
	Layers map[io.ReaderAt]string
	// Output identifies the host streams the container writes to
	// (OutputStdout, OutputStderr; others are not carried over).
	Output func(io.Writer) int
	// TTY is the container's terminal, if any (Restored.TTY).
	TTY *TTY
}

// Checkpoint writes the state of the running kernel to w. The container is
// stopped while this runs and continues afterwards.
func (k *Kernel) Checkpoint(w io.Writer, o CheckpointOptions) error {
	if k.GPU {
		return errors.New("kernel: a container using the GPU cannot be checkpointed")
	}
	if k.Audio != AudioNone || k.Video || k.Cameras || k.Location {
		return errors.New("kernel: a container using sound, video or location devices cannot be checkpointed")
	}
	if k.Screen != nil {
		return errors.New("kernel: a container with a screen cannot be checkpointed")
	}
	if k.dockerds.Load() > 0 {
		return errors.New("kernel: a container that runs a Docker daemon cannot be checkpointed")
	}
	if len(k.dynMounts()) > 0 {
		return errors.New("kernel: a container that mounted file systems cannot be checkpointed")
	}
	if k.anyAIO() {
		return errors.New("kernel: a container with Linux AIO contexts (io_setup) cannot be checkpointed")
	}
	if !k.Running() {
		return errors.New("kernel: the container is not running")
	}
	if k.anyTraced() {
		return errors.New("kernel: a process is being debugged (ptrace)")
	}
	if err := k.freeze(); err != nil {
		return err
	}
	defer k.thaw()
	// The header is as long as saved memory must be aligned, so that a
	// copy can map it (vm.PhysMem.Load).
	bw := bufio.NewWriterSize(w, 1<<20)
	cw := &countWriter{w: bw}
	hdr := make([]byte, ckHeader)
	copy(hdr, ckMagic)
	if _, err := cw.Write(hdr); err != nil {
		return err
	}
	mem, err := k.M.Mem.Save(cw)
	if err != nil {
		return err
	}
	ramLen := cw.n - ckHeader
	s := newSaver(k, o, cw)
	if err := s.run(mem); err != nil {
		return err
	}
	blobLen := cw.n - ramLen - ckHeader
	if err := gob.NewEncoder(cw).Encode(s.img); err != nil {
		return err
	}
	gobLen := cw.n - blobLen - ramLen - ckHeader
	var tr [32]byte
	binary.LittleEndian.PutUint64(tr[0:], uint64(ramLen))
	binary.LittleEndian.PutUint64(tr[8:], uint64(blobLen))
	binary.LittleEndian.PutUint64(tr[16:], uint64(gobLen))
	copy(tr[24:], ckMagic)
	if _, err := cw.Write(tr[:]); err != nil {
		return err
	}
	return bw.Flush()
}

// ckHeader is the length of the header: the magic and padding up to where
// the saved memory starts.
const ckHeader = vm.SaveAlign

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// errSave aborts a checkpoint (panicked through the saver).
type errSave struct{ err error }

// recoverSave, deferred, makes that panic the error of saving or restoring.
func recoverSave(err *error) {
	if r := recover(); r != nil {
		e, ok := r.(errSave)
		if !ok {
			panic(r)
		}
		*err = e.err
	}
}

type saver struct {
	k    *Kernel
	o    CheckpointOptions
	img  *ckImage
	fs   *vfs.Saver
	blob int64 // where the blob area starts in the output

	procs    map[*Process]int
	threads  map[*Thread]int
	files    map[*File]int
	fdts     map[*FDTable]int
	fsctx    map[*FSContext]int
	sighs    map[*SigHand]int
	mms      map[*mm.AddressSpace]int
	objs     map[*mm.SharedObject]int
	pipes    map[*pipe]int
	socks    map[*socket]int
	ttys     map[*TTY]int
	shms     map[*shmSeg]int
	seccomps map[*seccomp]int
	mqs      map[*posixMQ]int
	fixups   []func()
}

func newSaver(k *Kernel, o CheckpointOptions, cw *countWriter) *saver {
	s := &saver{
		k: k, o: o, img: &ckImage{Version: ckVersion}, blob: cw.n,
		procs: map[*Process]int{}, threads: map[*Thread]int{}, files: map[*File]int{},
		fdts: map[*FDTable]int{}, fsctx: map[*FSContext]int{}, sighs: map[*SigHand]int{},
		mms: map[*mm.AddressSpace]int{}, objs: map[*mm.SharedObject]int{}, pipes: map[*pipe]int{},
		socks: map[*socket]int{}, ttys: map[*TTY]int{}, shms: map[*shmSeg]int{},
		seccomps: map[*seccomp]int{}, mqs: map[*posixMQ]int{},
	}
	s.fs = &vfs.Saver{
		Upper: o.Upper, As: o.UpperAs, Layers: o.Layers,
		Blob: func(p []byte) (int64, error) {
			off := cw.n - s.blob
			_, err := cw.Write(p)
			return off, err
		},
		Ext: func(n *vfs.Inode) (int, bool) {
			switch {
			case n == k.procRoot:
				return extProc, false
			case n == k.cgRoot:
				return extCgroup, false
			case n == k.mqRoot && n != nil:
				return extMqueue, false
			case k.cgRoot != nil && n.FS == k.cgRoot.FS:
				id := s.cgroupFile(n)
				return id, id == 0 // one that a program made: a plain node
			case n.FS == procFS:
				return 0, true // generated by this kernel: saved as a plain node
			}
			return 0, false
		},
	}
	return s
}

// Numbers of vfs.Saver.Ext: what this kernel has in every container.
const (
	extProc   = 1
	extCgroup = 2 // and what is in it, by name, from 3 on
	extMqueue = 1 << 30
)

func (s *saver) fail(format string, args ...any) {
	panic(errSave{fmt.Errorf("kernel: checkpoint: "+format, args...)})
}

func (s *saver) run(mem *vm.MemImage) (err error) {
	defer func() {
		if werr := s.fs.Wait(); err == nil {
			err = werr
		}
	}()
	defer recoverSave(&err)
	s.kernel(mem)
	return nil
}

func (s *saver) ino(n *vfs.Inode) int {
	id, err := s.fs.Inode(n)
	if err != nil {
		s.fail("%v", err)
	}
	return id
}

func (s *saver) output(w io.Writer) int {
	if s.o.Output == nil || w == nil {
		return OutputNone
	}
	return s.o.Output(w)
}

func (s *saver) kernel(mem *vm.MemImage) {
	k, img := s.k, s.img
	img.Mem = mem
	img.RAM = k.M.Mem.Size
	img.VCPUs = k.M.NumVP()
	img.Hostname, img.Boot = k.Hostname, k.Boot
	img.Clock = k.saveClock()
	img.Used = s.used()
	k.mu.Lock()
	img.NextID = k.nextID
	procs := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		procs = append(procs, p)
	}
	threads := make([]*Thread, 0, len(k.threads))
	for _, t := range k.threads {
		threads = append(threads, t)
	}
	initp, net, ipcs := k.init, k.Net, k.ipcs
	k.mu.Unlock()

	if net != nil {
		img.Net = s.net(net)
	}
	img.Root = s.ino(k.Root)
	s.ptys(&k.ptys)
	k.watches.mu.Lock()
	img.Cookie = k.watches.cookie
	k.watches.mu.Unlock()
	for _, t := range threads {
		s.thread(t)
	}
	for _, p := range procs {
		s.proc(p)
	}
	img.Init = s.proc(initp)
	img.Locks = s.locks(&k.locks)
	if ipcs != nil {
		img.IPC = s.ipc(ipcs)
	}
	img.MainTTY = s.tty(s.o.TTY)
	img.ShmFS = s.fs.FS(k.shmFS)
	k.sharedMu.Lock()
	objs := make(map[*vfs.Inode]*mm.SharedObject, len(k.sharedObjs))
	for n, o := range k.sharedObjs {
		objs[n] = o
	}
	k.sharedMu.Unlock()
	img.SharedObjs = map[int]int{}
	for n, o := range objs {
		img.SharedObjs[s.ino(n)] = s.shared(o)
	}
	k.unsupported.Range(func(key, _ any) bool {
		if str, ok := key.(string); ok {
			img.Unsupp = append(img.Unsupp, str)
		}
		return true
	})
	// Epoll items, FIFOs and bound sockets of the inodes saved so far may
	// bring in more objects: repeat until nothing new appears.
	img.InodePipe, img.InodeSock = map[int]int{}, map[int]int{}
	seen := map[int]bool{}
	for {
		for len(s.fixups) > 0 {
			f := s.fixups[0]
			s.fixups = s.fixups[1:]
			f()
		}
		type pair struct {
			n  *vfs.Inode
			id int
		}
		var todo []pair
		s.fs.Each(func(n *vfs.Inode, id int) {
			if !seen[id] {
				todo = append(todo, pair{n, id})
			}
		})
		if len(todo) == 0 {
			break
		}
		for _, x := range todo {
			seen[x.id] = true
			if p, ok := x.n.Pipe.(*pipe); ok && p != nil {
				img.InodePipe[x.id] = s.pipe(p)
			}
			// Those that host code answers are made again for the copy.
			if so, ok := x.n.Socket.(*socket); ok && so != nil && so.hostServe == nil {
				img.InodeSock[x.id] = s.sock(so)
			}
		}
	}
	img.FS = s.fs.Image()
}

func (q *sigQueue) save() ckSigQ {
	q.mu.Lock()
	defer q.mu.Unlock()
	return ckSigQ{Mask: q.mask.Load(), Info: append([]SigInfo(nil), q.info...)}
}

func (s *saver) thread(t *Thread) int {
	if t == nil {
		return 0
	}
	if id, ok := s.threads[t]; ok {
		return id
	}
	s.k.fz.mu.Lock()
	snap := t.snap
	s.k.fz.mu.Unlock()
	if snap == nil {
		s.fail("thread %d did not stop", t.TID)
	}
	s.img.Threads = append(s.img.Threads, ckThread{})
	id := len(s.img.Threads)
	s.threads[t] = id
	r := ckThread{
		TID: t.TID, Sigmask: t.sigmask.Load(), SavedMask: t.savedMask, HasSaved: t.hasSaved,
		Pending: t.pending.save(), AltSP: t.altSP, AltSize: t.altSize, AltFlags: t.altFlags,
		ClearTID: t.clearTID, Robust: t.robust, Regs: snap.regs, Kind: snap.kind,
		Name: t.name, Seccomp: s.seccomp(t.seccomp.Load()), CPU: t.cpu.read().save(),
		Sched: ckSched{t.sched.policy, t.sched.priority, t.sched.nice, t.sched.affinity},
	}
	if snap.kind == freezeSyscall {
		r.Waiting, r.Left = true, t.until.remaining()
	}
	if snap.kind == freezeSyscall && r.HasSaved {
		// The call (sigsuspend, ppoll, pselect) runs again and swaps the
		// mask again: start from the mask it saved.
		r.Sigmask, r.HasSaved = r.SavedMask, false
	}
	r.P = s.proc(t.P)
	if snap.kind == freezeVfork || snap.kind == freezeVforkDone {
		r.VforkChild = s.proc(snap.child)
	}
	s.img.Threads[id-1] = r
	return id
}

func (s *saver) proc(p *Process) int {
	if p == nil {
		return 0
	}
	if id, ok := s.procs[p]; ok {
		return id
	}
	s.img.Procs = append(s.img.Procs, ckProc{})
	id := len(s.img.Procs)
	s.procs[p] = id
	p.mu.Lock()
	r := ckProc{
		PID: p.PID, PGID: p.PGID, SID: p.SID, Creds: credsRec(p.Creds),
		Exe: p.Exe, Argv: p.Argv, Envp: p.Envp, Comm: p.Comm, Ran: p.ran,
		Exiting: p.exiting, Zombie: p.zombie, Reaped: p.reaped, Status: p.status,
		ExitSignal: p.exitSignal, Personality: p.personality, MMShared: p.mmShared, Start: p.start,
		Rlimits: make(map[int][2]uint64, len(p.rlimits)),
		Vfork:   p.vforkDone != nil, Stopped: p.stoppedFlag.Load(), StopReport: p.stopReport, ContReport: p.contReport,
	}
	for k, v := range p.rlimits {
		r.Rlimits[k] = v
	}
	parent, ctty := p.parent, p.ctty.Load()
	threads := make([]*Thread, 0, len(p.threads))
	for _, t := range p.threads {
		threads = append(threads, t)
	}
	children := make([]*Process, 0, len(p.children))
	for _, c := range p.children {
		children = append(children, c)
	}
	mmp, fds, fsc, sig := p.MM, p.FDs, p.FS, p.Sig
	shmAtt := make(map[uint64]*shmSeg, len(p.shmAtt))
	for a, sg := range p.shmAtt {
		shmAtt[a] = sg
	}
	timers := p.timers
	maker := p.maker.Load()
	r.DeathSig, r.Subreaper, r.Undumpable, r.Auxv = p.deathSig.Load(), p.subreaper, p.undumpable.Load(), p.auxv
	r.StopSig = p.stopSig.Load()
	r.CPU = p.cpuGone.save()
	itimers := p.cpuItimers
	if p.itimer != nil {
		r.ItimerLeft = max(p.itimerNext-monotonicNow(), time.Nanosecond)
		r.ItimerIval = p.itimerIval
	}
	p.mu.Unlock()
	r.KidsCPU = p.childTimes().save()
	for i, a := range itimers {
		r.CPUItimers[i] = s.alarm(a)
	}
	if maker != nil && !maker.exited.Load() {
		r.Maker = s.thread(maker)
	}
	r.SharedPending = p.sharedPending.save()
	r.Parent = s.proc(parent)
	r.InitFor = s.proc(p.initFor)
	r.Ctty = s.tty(ctty)
	for _, t := range threads {
		r.Threads = append(r.Threads, s.thread(t))
	}
	for _, c := range children {
		r.Children = append(r.Children, s.proc(c))
	}
	r.MM = s.mm(mmp)
	r.FDs = s.fdTable(fds)
	r.FS = s.fsContext(fsc)
	r.Sig = s.sigHand(sig)
	if len(shmAtt) > 0 {
		r.ShmAtt = make(map[uint64]int, len(shmAtt))
		for a, sg := range shmAtt {
			r.ShmAtt[a] = s.shm(sg)
		}
	}
	if timers != nil {
		r.Timers = s.timerTable(timers)
	}
	s.img.Procs[id-1] = r
	return id
}

func (s *saver) fdTable(t *FDTable) int {
	if t == nil {
		return 0
	}
	if id, ok := s.fdts[t]; ok {
		return id
	}
	s.img.FDTables = append(s.img.FDTables, ckFDTable{})
	id := len(s.img.FDTables)
	s.fdts[t] = id
	t.mu.Lock()
	ents := make(map[int]fdEntry, len(t.fds))
	for fd, e := range t.fds {
		ents[fd] = e
	}
	t.mu.Unlock()
	r := ckFDTable{FDs: make(map[int]ckFD, len(ents))}
	for fd, e := range ents {
		r.FDs[fd] = ckFD{s.fileRef(e.f), e.cloexec}
	}
	s.img.FDTables[id-1] = r
	return id
}

// locks records the file locks of the descriptor tables and files saved.
func (s *saver) locks(lt *lockTable) []ckLock {
	type held struct {
		n *vfs.Inode
		l fileLock
	}
	var all []held
	lt.mu.Lock()
	for n, il := range lt.inodes {
		for _, l := range il.locks {
			all = append(all, held{n, l})
		}
	}
	lt.mu.Unlock()
	var out []ckLock
	for _, h := range all {
		r := ckLock{Kind: uint8(h.l.kind), Write: h.l.write, Start: h.l.start, End: h.l.end, PID: h.l.pid}
		switch o := h.l.owner.(type) {
		case *FDTable:
			id, ok := s.fdts[o]
			if !ok {
				continue // of a process that is gone
			}
			r.FDTable = id
		case *File:
			r.File = s.file(o) // a lock does not keep the file open
		}
		r.Inode = s.ino(h.n)
		out = append(out, r)
	}
	return out
}

func (s *saver) fsContext(f *FSContext) int {
	if f == nil {
		return 0
	}
	if id, ok := s.fsctx[f]; ok {
		return id
	}
	f.mu.Lock()
	root, cwd, umask := f.Root, f.Cwd, f.Umask
	f.mu.Unlock()
	s.img.FSContexts = append(s.img.FSContexts, ckFSContext{})
	id := len(s.img.FSContexts)
	s.fsctx[f] = id
	s.img.FSContexts[id-1] = ckFSContext{Root: s.ino(root), Cwd: s.ino(cwd), Umask: umask}
	return id
}

func (s *saver) sigHand(h *SigHand) int {
	if h == nil {
		return 0
	}
	if id, ok := s.sighs[h]; ok {
		return id
	}
	h.mu.Lock()
	r := ckSigHand{Act: h.act}
	h.mu.Unlock()
	s.img.SigHands = append(s.img.SigHands, r)
	id := len(s.img.SigHands)
	s.sighs[h] = id
	return id
}

func (s *saver) timerTable(t *timerTable) *ckTimerTab {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := &ckTimerTab{Next: t.next}
	for _, pt := range t.timers {
		pt.mu.Lock()
		ct := ckTimer{
			ID: pt.id, Clock: pt.clock, Signo: pt.signo, Notify: pt.notify, TID: pt.tid,
			Value: pt.value, Interval: pt.interval, Overrun: pt.overrun, Missed: pt.missed, Armed: pt.armed,
		}
		if pt.alarm != nil {
			a := s.alarm(pt.alarm)
			ct.OnCPU, ct.Left, ct.Interval = s.alarmClock(pt.alarm), a.Left, a.Interval
		}
		if pt.armed {
			ct.Left = max(pt.next-monotonicNow(), 0)
		}
		pt.mu.Unlock()
		r.Timers = append(r.Timers, ct)
	}
	return r
}

func (s *saver) mm(as *mm.AddressSpace) int {
	if as == nil {
		return 0
	}
	if id, ok := s.mms[as]; ok {
		return id
	}
	s.img.MMs = append(s.img.MMs, nil)
	id := len(s.img.MMs)
	s.mms[as] = id
	img, err := as.Export(func(b mm.Backing) (int, error) {
		r, ok := b.(inodeReader)
		if !ok {
			return 0, fmt.Errorf("a mapping of %T", b)
		}
		return s.ino(r.ino), nil
	}, func(o *mm.SharedObject) (int, error) { return s.shared(o), nil })
	if err != nil {
		s.fail("cannot save %v", err)
	}
	if r, ok := as.Native().(interface{ TextRange() (uint64, uint64) }); ok {
		va, n := r.TextRange()
		img.Native = [2]uint64{va, n}
	}
	if r, ok := as.Native().(interface{ GoRanges() [][2]uint64 }); ok {
		img.NativeGo = r.GoRanges()
	}
	s.img.MMs[id-1] = img
	return id
}

func (s *saver) shared(o *mm.SharedObject) int {
	if o == nil {
		return 0
	}
	if id, ok := s.objs[o]; ok {
		return id
	}
	s.img.Shared = append(s.img.Shared, ckShared{})
	id := len(s.img.Shared)
	s.objs[o] = id
	img, file, wfile := o.Export()
	r := ckShared{Img: img}
	switch b := file.(type) {
	case nil:
	case fileReader:
		r.File = s.ino(b.ino)
	default:
		s.fail("cannot save a shared mapping of %T", b)
	}
	if wfile != nil {
		d, ok := wfile.(vfs.Data)
		if !ok {
			s.fail("cannot save a shared mapping written to %T", wfile)
		}
		var err error
		if r.Writer, err = s.fs.Data(d); err != nil {
			s.fail("%v", err)
		}
	}
	s.img.Shared[id-1] = r
	return id
}

func (s *saver) ipc(st *ipcState) *ckIPC {
	st.mu.Lock()
	shm := make(map[int]*shmSeg, len(st.shm))
	for id, sg := range st.shm {
		shm[id] = sg
	}
	r := &ckIPC{NextID: st.nextID, Shm: map[int]int{}, MQ: map[string]int{}}
	undo := make([]map[*Process][]int, 0, len(st.sem))
	for _, sm := range st.sem {
		r.Sem = append(r.Sem, ckSem{
			ID: sm.id, Key: int(sm.key), Vals: append([]int(nil), sm.vals...), PIDs: append([]int32(nil), sm.pids...),
			Mode: sm.mode, UID: sm.uid, GID: sm.gid, Ctime: sm.ctime, Otime: sm.otime, Removed: sm.removed,
		})
		undo = append(undo, sm.undo)
	}
	for _, q := range st.msg {
		r.Msg = append(r.Msg, q.save())
	}
	mqs := make(map[string]*posixMQ, len(st.mq))
	for name, q := range st.mq {
		mqs[name] = q
	}
	st.mu.Unlock()
	for i, m := range undo {
		r.Sem[i].Undo = make(map[int][]int, len(m))
		for p, u := range m {
			r.Sem[i].Undo[s.proc(p)] = append([]int(nil), u...)
		}
	}
	for name, q := range mqs {
		r.MQ[name] = s.mq(q)
	}
	for id, sg := range shm {
		r.Shm[id] = s.shm(sg)
	}
	return r
}

// shm saves a segment. Its fields are guarded by the IPC state's mu, which
// nobody holds while the kernel is stopped.
func (s *saver) shm(sg *shmSeg) int {
	if id, ok := s.shms[sg]; ok {
		return id
	}
	s.img.Shm = append(s.img.Shm, ckShm{})
	id := len(s.img.Shm)
	s.shms[sg] = id
	s.img.Shm[id-1] = ckShm{
		ID: sg.id, Key: sg.key, Size: sg.size, Obj: s.shared(sg.obj), Mode: sg.mode, UID: sg.uid, GID: sg.gid,
		CUID: sg.cuid, CGID: sg.cgid, CPID: sg.cpid, LPID: sg.lpid, Nattch: sg.nattch, Removed: sg.removed,
		Atime: sg.atime, Dtime: sg.dtime, Ctime: sg.ctime,
	}
	return id
}

// fileRef saves f for a holder of a reference (descriptor, message in
// flight); the copy's reference count is the number of these.
func (s *saver) fileRef(f *File) int {
	id := s.file(f)
	if id != 0 {
		s.img.Files[id-1].Refs++
	}
	return id
}

func (s *saver) file(f *File) int {
	if f == nil {
		return 0
	}
	if id, ok := s.files[f]; ok {
		return id
	}
	s.img.Files = append(s.img.Files, ckFile{})
	id := len(s.img.Files)
	s.files[f] = id
	f.mu.Lock()
	r := ckFile{Path: f.Path, Off: f.Off, DirNames: append([]string(nil), f.dirNames...)}
	f.mu.Unlock()
	r.Flags = f.flags.Load()
	r.Inode = s.ino(f.Inode)
	if f.k != nil {
		r.Notify, r.AtDir, r.AtName = true, s.ino(f.at.dir), f.at.name
	}
	ops := s.ops(f, f.Ops)
	refs := s.img.Files[id-1].Refs // counted while saving the ops
	r.Ops, r.Refs = ops, refs
	s.img.Files[id-1] = r
	return id
}

func (s *saver) ops(f *File, ops FileOps) ckOps {
	switch o := ops.(type) {
	case *regFile:
		return ckOps{Kind: okReg, Ino: s.ino(o.ino), Open: o.release != nil}
	case *genFile:
		return ckOps{Kind: okGen, Ino: s.ino(o.ino), Data: o.data}
	case *dirFile:
		return ckOps{Kind: okDir, Ino: s.ino(o.ino)}
	case *pathFile:
		return ckOps{Kind: okPath, Ino: s.ino(o.ino)}
	case devFile:
		inner := s.ops(f, o.FileOps)
		return ckOps{Kind: okDev, Ino: s.ino(o.ino), Inner: &inner}
	case devNull:
		return ckOps{Kind: okNull}
	case devZero:
		return ckOps{Kind: okZero}
	case devFull:
		return ckOps{Kind: okFull}
	case devRandom:
		return ckOps{Kind: okRandom}
	case *inotifyFile:
		return ckOps{Kind: okInotify, Inotify: s.inotify(o)}
	case *pipeEnd:
		return ckOps{Kind: okPipe, Pipe: s.pipe(o.p), Write: o.write, Ino: s.ino(o.ino)}
	case *rdwrFifo:
		return ckOps{Kind: okFifoRW, Pipe: s.pipe(o.p), Ino: s.ino(o.ino)}
	case *socket:
		return ckOps{Kind: okSocket, Socket: s.sock(o)}
	case *netlinkSock:
		o.mu.Lock()
		defer o.mu.Unlock()
		r := &ckNetlink{Proto: o.proto, PID: o.pid}
		for _, b := range o.resp {
			r.Resp = append(r.Resp, append([]byte(nil), b...))
		}
		return ckOps{Kind: okNetlink, Netlink: r}
	case *epollFile:
		id := s.files[f]
		s.fixups = append(s.fixups, func() { s.epoll(o, id) })
		return ckOps{Kind: okEpoll}
	case *eventFD:
		o.mu.Lock()
		defer o.mu.Unlock()
		return ckOps{Kind: okEvent, Count: o.count, Sem: o.semaphore}
	case *timerFD:
		o.mu.Lock()
		defer o.mu.Unlock()
		r := &ckTimerFD{Clock: o.clock, Interval: o.interval, Expired: o.expired, Armed: o.timer != nil}
		if r.Armed {
			r.Left = max(o.next-monotonicNow(), 0)
		}
		return ckOps{Kind: okTimer, Timer: r}
	case *signalFD:
		o.mu.Lock()
		mask, p := o.mask, o.p
		o.mu.Unlock()
		return ckOps{Kind: okSignal, Mask: mask, P: s.proc(p)}
	case *ttyFile:
		return ckOps{Kind: okTTY, TTY: s.tty(o.tty)}
	case *ptmxFile:
		return ckOps{Kind: okPtmx, TTY: s.tty(o.tty)}
	case *hostInput:
		o.mu.Lock()
		defer o.mu.Unlock()
		return ckOps{Kind: okInput, Data: append([]byte(nil), o.buf...), EOF: o.eof}
	case *hostOutput:
		return ckOps{Kind: okOutput, Output: s.output(o.w)}
	case *pidFD:
		r := ckOps{Kind: okPidFD, P: s.proc(o.p)}
		if o.t != nil && o.t.exited.Load() {
			r.DeadTID = o.t.TID
		} else if o.t != nil {
			r.Thread = s.thread(o.t)
		}
		return r
	case *mqFile:
		return ckOps{Kind: okMQ, MQ: s.mq(o.mq)}
	case *memFile:
		r := ckOps{Kind: okMem, Ino: s.ino(o.ino)}
		if o.mem != nil && !o.mem.Released() {
			r.MM = s.mm(o.mem)
		}
		return r
	}
	s.fail("cannot save an open %T (%s)", ops, f.Path)
	return ckOps{}
}

func (s *saver) epoll(e *epollFile, id int) {
	type item struct {
		f  *File
		it ckEpollItem
	}
	e.mu.Lock()
	var items []item
	for f, m := range e.items {
		for _, it := range m {
			items = append(items, item{f, ckEpollItem{FD: it.fd, Events: it.events, Data: it.data,
				Disabled: it.disabled, LastRev: it.lastRev, EdgePending: len(it.ch) > 0}})
		}
	}
	e.mu.Unlock()
	var out []ckEpollItem
	for _, x := range items {
		x.it.File = s.file(x.f)
		out = append(out, x.it)
	}
	s.img.Files[id-1].Ops.Epoll = out
}

func (s *saver) pipe(p *pipe) int {
	if id, ok := s.pipes[p]; ok {
		return id
	}
	p.mu.Lock()
	s.img.Pipes = append(s.img.Pipes, ckPipe{Buf: append([]byte(nil), p.buf...), ID: p.id, Limit: p.limit})
	p.mu.Unlock()
	id := len(s.img.Pipes)
	s.pipes[p] = id
	return id
}

// inotify saves an inotify instance.
func (s *saver) inotify(in *inotifyFile) *ckInotify {
	fw := &in.k.watches
	fw.mu.Lock()
	r := &ckInotify{LastWD: in.lastWD}
	for _, e := range in.queue {
		r.Queue = append(r.Queue, ckEvent{e.wd, e.mask, e.cookie, e.name})
	}
	var inos []*vfs.Inode
	for _, w := range in.watches {
		r.Watches = append(r.Watches, ckWatch{WD: w.wd, Mask: w.mask})
		inos = append(inos, w.ino)
	}
	fw.mu.Unlock()
	for i, n := range inos {
		r.Watches[i].Ino = s.ino(n)
	}
	return r
}

// ptys saves the terminals in /dev/pts.
func (s *saver) ptys(pt *ptyTable) {
	pt.mu.Lock()
	ttys := make(map[int]*TTY, len(pt.ttys))
	for i, t := range pt.ttys {
		ttys[i] = t
	}
	pt.mu.Unlock()
	s.img.Pts = s.ino(pt.dir)
	s.img.Ptys = make(map[int]int, len(ttys))
	for i, t := range ttys {
		s.img.Ptys[i] = s.tty(t)
	}
}

func (s *saver) tty(t *TTY) int {
	if t == nil {
		return 0
	}
	if id, ok := s.ttys[t]; ok {
		return id
	}
	t.mu.Lock()
	r := ckTTY{
		Iflag: t.tio.iflag, Oflag: t.tio.oflag, Cflag: t.tio.cflag, Lflag: t.tio.lflag, Line: t.tio.line, CC: t.tio.cc,
		Cooked: append([]byte(nil), t.cooked...), LineBuf: append([]byte(nil), t.line...),
		EOFs: append([]int(nil), t.eofs...), Hup: t.hup, Rows: t.rows, Cols: t.cols, SID: t.sid, FG: t.fg,
		Index: t.index, Pty: t.pty, Locked: t.locked, SlaveClosed: t.slaveClosed, OutBuf: append([]byte(nil), t.outBuf...),
	}
	out, ino, owner := t.out, t.ino, t.owner
	t.mu.Unlock()
	s.img.TTYs = append(s.img.TTYs, ckTTY{})
	id := len(s.img.TTYs)
	s.ttys[t] = id
	r.Output = s.output(out)
	r.Ino = s.ino(ino)
	r.Owner = s.proc(owner)
	s.img.TTYs[id-1] = r
	return id
}

func (s *saver) net(n *NetConfig) *ckNet {
	n.mu.Lock()
	r := &ckNet{IP: n.IP.String(), Gateway: n.Gateway.String(), Isolated: n.Isolated, NextPort: n.nextPort,
		Listeners: map[uint16][]int{}, UDP: map[uint16][]int{}, Abs: map[string]int{}}
	for _, o := range n.own {
		r.Own = append(r.Own, o.Prefix)
	}
	listeners := make(map[uint16][]*socket, len(n.listeners))
	for p, ls := range n.listeners {
		listeners[p] = append([]*socket(nil), ls...)
	}
	udp := make(map[uint16][]*socket, len(n.udp))
	for p, ss := range n.udp {
		udp[p] = append([]*socket(nil), ss...)
	}
	abs := make(map[string]*socket, len(n.unixAbs))
	for p, so := range n.unixAbs {
		abs[p] = so
	}
	n.mu.Unlock()
	for p, ls := range listeners {
		for _, so := range ls {
			r.Listeners[p] = append(r.Listeners[p], s.sock(so))
		}
	}
	for p, ss := range udp {
		for _, so := range ss {
			r.UDP[p] = append(r.UDP[p], s.sock(so))
		}
	}
	for p, so := range abs {
		r.Abs[p] = s.sock(so)
	}
	return r
}

func (s *saver) sock(so *socket) int {
	if so == nil {
		return 0
	}
	if id, ok := s.socks[so]; ok {
		return id
	}
	s.img.Sockets = append(s.img.Sockets, ckSocket{})
	id := len(s.img.Sockets)
	s.socks[so] = id
	so.mu.Lock()
	r := ckSocket{
		Family: so.family, Typ: so.typ, Proto: so.proto, State: int(so.state),
		Local: addrRec(so.local), Remote: addrRec(so.remote),
		ConnErr: int(so.connErr), SoErr: int(so.soErr), ShutRd: so.shutRd, ShutWr: so.shutWr,
		Opts: make(map[[2]int][]byte, len(so.opts)), Cred: so.cred, PeerCred: so.peerCred, PassCred: so.passCred,
		UDP: so.udp != nil, Ino: so.ino.Load(),
	}
	for k, v := range so.opts {
		r.Opts[k] = append([]byte(nil), v...)
	}
	so.rx.mu.Lock()
	r.RxData = append([]byte(nil), so.rx.data...)
	r.RxEOF = so.rx.eof
	r.RxSizes = append([]int(nil), so.rx.sizes...)
	anc := append([]rights(nil), so.rx.anc...)
	so.rx.mu.Unlock()
	peer, conn, bound, file := so.peer, so.conn, so.bound, so.file
	backlog := append([]*socket(nil), so.backlog...)
	dgrams := append([]datagram(nil), so.dgrams...)
	so.mu.Unlock()
	for _, a := range anc {
		cr := ckRights{At: a.at}
		if a.cred != nil {
			c := *a.cred
			cr.Cred = &c
		}
		for _, f := range a.files {
			cr.Files = append(cr.Files, s.fileRef(f))
		}
		r.Anc = append(r.Anc, cr)
	}
	for _, d := range dgrams {
		cd := ckDgram{Data: append([]byte(nil), d.data...), From: addrRec(d.from), Cred: d.cred}
		for _, f := range d.anc {
			cd.Anc = append(cd.Anc, s.fileRef(f))
		}
		r.Dgrams = append(r.Dgrams, cd)
	}
	switch {
	case conn != nil:
		// A connection to the host belongs to the source; here it is reset.
		r.RxEOF, r.ShutWr = true, true
	case so.state == ssConnecting:
		// Dialing the host on behalf of the source: start over.
		r.State = int(ssBound)
		r.Remote = ckSockAddr{}
		r.SoErr = int(ECONNREFUSED)
	}
	r.Peer = s.sock(peer)
	for _, b := range backlog {
		if b.conn != nil {
			continue // a host connection to the source's published port
		}
		r.Backlog = append(r.Backlog, s.sock(b))
	}
	r.RcvTimeo, r.SndTimeo = so.rcvTimeo.Load(), so.sndTimeo.Load()
	r.Groups = so.groups
	r.Bound = s.ino(bound)
	r.File = s.file(file)
	s.img.Sockets[id-1] = r
	return id
}
