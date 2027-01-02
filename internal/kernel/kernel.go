// Package kernel implements the Linux system call interface for guest
// programs running at EL0 in a WHP partition.
package kernel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/bacon/internal/audio"
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/screen"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/winevent"
	"github.com/shibukawa/hwsensor/location"
)

// Kernel is one container's kernel instance.
type Kernel struct {
	ns nsFiles // /proc/PID/ns (nsfs.go)

	bootParamsOnce sync.Once
	bootParams     map[string]string // Android's (bootParam)
	// pipeMax is /proc/sys/fs/pipe-max-size as written; 0: pipeMaxDefault.
	pipeMax     atomic.Int64
	M           *vm.Machine
	Root        *vfs.Inode
	Hostname    string
	Trace       io.Writer // strace-like output when non-nil
	TraceFaults bool
	Events      winevent.Container // who the events of processes are about
	GPU         bool               // provide the GPU (/dev/dxg or /dev/dri); set before SetupMounts
	NoGPU       string             // why Android has none, if it was to have it (Devices)
	// HostPorts returns host code for an address of the loopback network on
	// which no program of the container listens, or nil.
	HostPorts func(dst netip.AddrPort) func(net.Conn)
	// OnSighting is called while the kernel is watched, see Watch. It must not
	// block. Set it before the first process starts.
	OnSighting func(Sighting)
	// OnBurst is called while the kernel is watched with the data that went
	// through TCP connections. The same rules apply.
	OnBurst func(Burst)
	// NewTap is asked when a request of HTTP starts on a connection that the
	// container accepted. It returns who follows the connection, or nil. Set
	// it before the first process starts.
	NewTap func(from netip.Addr) Tap

	hostConns sync.Map // net.Conn of sockets with a read loop, see CloseHost
	vsockMu   sync.Mutex
	vsock     map[uint32]func(net.Conn) // the host's vsock ports, see ServeVsock
	served    sync.Map                  // *vfs.Inode -> its *socket, of ServeUnix; see CloseHost

	watchUntil atomic.Int64  // ns after watchEpoch; 0: not watched
	flows      atomic.Uint64 // numbers of the connections in Burst
	usageLog   usageLog

	// Privileged is docker run --privileged (SetPrivileged). HostDial, which only such
	// containers have, connects c to a part of bacon serve (see package nest)
	// and returns when both directions have ended.
	Privileged bool
	HostDial   func(what string, c net.Conn)

	Audio   AudioMode // provide /dev/snd; set before SetupMounts
	Video   bool      // provide the codec devices; set before SetupMounts
	Cameras bool      // provide the host's cameras (/dev/videoN); set before SetupMounts
	Android bool      // provide what Android expects: binder, selinuxfs; set before SetupMounts
	// Location provides the host's location to Android (/dev/hvc7, gnss.go);
	// set before SetupMounts.
	Location bool
	TimeZone string // Android's (IANA's name; androidboot.bacon.timezone), "" for UTC
	// HostLocation gives the host's fixes to f until ctx ends; location.Watch
	// if nil. Set before SetupMounts.
	HostLocation func(ctx context.Context, f func(location.Fix)) error
	// MicHost opens the microphone for /dev/snd's capture device, and
	// CameraHost the cameras, where this process may not (Windows' restricted
	// token). nil: this process opens them. Set before SetupMounts.
	MicHost    audio.MicHost
	CameraHost CameraHost
	// Screen is the display (/dev/dri/card0) and its input devices
	// (/dev/input); nil: none. Set before SetupMounts.
	Screen *screen.Server
	Limits Limits   // set before SetupMounts
	Conf   HostConf // likewise
	Boot   time.Time
	bootID string // /proc/sys/kernel/random/boot_id, fixed for this kernel

	mu      sync.Mutex
	procs   map[int]*Process
	threads map[int]*Thread
	nextID  int

	// mmBorrowers counts the processes that run in another's address space
	// (CLONE_VM without CLONE_THREAD: vfork). While there are none, the
	// threads of an address space are those of its process (kickOthers).
	mmBorrowers atomic.Int64
	init        *Process
	done        chan struct{}
	mpOnce      sync.Once
	mp          *memPressure // Android's memory pressure (mempressure.go)
	zsOnce      sync.Once    // starts the zero sweep (zerosweep.go)
	exit        int

	futex       futexTable
	alarms      cpuAlarms
	throttle    throttle
	traceMu     sync.Mutex // guards who traces whom, see tracee
	memPeak     maxUint64  // as far as anybody has looked
	oomKills    atomic.Uint64
	ptys        ptyTable
	watches     fileWatches
	ipcs        *ipcState
	running     sync.WaitGroup // thread goroutines (each owns a vCPU)
	sigtramp    uint64         // guest PA of the shared sigreturn trampoline page (amd64)
	clock       kclock         // CLOCK_MONOTONIC/REALTIME, vDSO data
	locks       lockTable      // file locks (locks.go)
	loops       loopTable      // loop devices of privileged containers (loop.go)
	mountMu     sync.Mutex
	mounts      []dynMount   // under mountMu
	ownMounts   []*vfs.Inode // where SetupMounts mounted /proc, /dev and /sys; under mountMu
	cgroupMu    sync.Mutex
	cgroups     map[*vfs.Inode]map[string]*vfs.Inode // the groups in each; under cgroupMu
	cgParent    map[*vfs.Inode]*vfs.Inode            // the group each is in; under cgroupMu
	cgMember    map[*Process]*vfs.Inode              // where processes are, if not in the root; likewise
	cgroupGen   atomic.Uint64                        // changes of who is in which cgroup (cgroup.events)
	cgroupQ     WaitQueue                            // woken on them
	dockerds    atomic.Int32                         // see dockerd.go
	unsupported sync.Map
	Net         *NetConfig
	sharedMu    sync.Mutex // separate from mu: page faults look up sharedObjs
	sharedObjs  map[*vfs.Inode]*mm.SharedObject
	procRoot    *vfs.Inode // mounted at /proc
	cgRoot      *vfs.Inode // mounted at /sys/fs/cgroup
	mqRoot      *vfs.Inode // /dev/mqueue
	shmFS       *vfs.FS    // of /dev/shm
	cpuGone     cpuTimes   // of processes that are no more; under mu
	pidsMax     uint64     // times Limits.Pids was reached; under mu
	idleSeen    time.Duration
	load        loadAvg
	bootOnce    sync.Once
	booted      time.Time // see bootAt
	traffic     traffic
	io          ioCount // only files
	fz          freezer
	paused      atomic.Bool // see Pause
	killed      atomic.Bool
	snd         *sndCard                        // nil without audio
	binders     [len(binderNames)]*binderDevice // nil without Android
	selinux     *selinuxFS                      // nil without Android
	kms         *kmsDevice                      // nil without Screen
	inputs      []*inputDev                     // likewise
	kmsg        *kmsgLog                        // /dev/kmsg; nil without Android
	sysctls     *sysctlStore                    // writable sysctls; nil without Android
	bpfOnce     sync.Once
	nfOnce      sync.Once
	rtOnce      sync.Once
	packets     packetSocks // Android's packet sockets (packet.go)
	icmpRawMu   sync.Mutex
	icmpRaw     map[*icmpSock]struct{} // raw ICMP sockets, which ICMP errors go to
	rt          *rtnlState             // Android's interfaces, addresses and routes: see rtnl()
	nf          *netfilter             // iptables' tables: see netfilter()
	bpfs        *bpfState              // bpf(2): see bpf()
	video       map[*vidFile]struct{}  // open codec devices; nil without video
	cams        []camInfo              // the host's cameras, /dev/video0 on (v4l2cam.go)
	gnss        *gnssSource            // the host's location, with Location (gnss.go)
	camFiles    map[*camFile]struct{}  // open cameras
}

// NewKernel creates a kernel for a container whose root is root.
func NewKernel(m *vm.Machine, root *vfs.Inode) (*Kernel, error) {
	k := &Kernel{
		M: m, Root: root, Hostname: "bacon", Boot: time.Now(), bootID: randomUUID(),
		procs: map[int]*Process{}, threads: map[int]*Thread{},
		nextID: 1, done: make(chan struct{}),
	}
	k.load.at = k.Boot
	k.fz.cond.L = &k.fz.mu
	if err := k.initArchPages(); err != nil {
		return nil, err
	}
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

// asid is the ASID of every address space, so that there are as many as
// there is memory for, not 255. On x86-64 it means nothing (no PCIDs). On
// arm64 the TLB is tagged with it, but a vCPU never meets two address
// spaces without a flush in between: one that takes a VP flushes, and so
// does a new root (vm.VCPU.Run).
const asid = 1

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
	// SELinux labels (selinux.go): of the process, the one before exec,
	// and those asked for the next program and new objects.
	seLabel, seLabelPrev, seExec, seFSCreate, seKeyCreate, seSockCreate string
	GID, EGID, SGID, FSGID                                              uint32
	Groups                                                              []uint32

	permitted, effective, inheritable, bounding, ambient CapSet

	secure     uint32 // PR_SET_SECUREBITS
	noNewPrivs bool
}

// FSContext is root/cwd/umask (shared with CLONE_FS).
type FSContext struct {
	mu    sync.Mutex
	Root  *vfs.Inode
	Cwd   *vfs.Inode
	Umask uint32
	// The path of Cwd under Root, as last found (cwdPath).
	path              string
	pathCwd, pathRoot *vfs.Inode
	pathGen           uint64
}

func (c *FSContext) clone() *FSContext {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &FSContext{Root: c.Root, Cwd: c.Cwd, Umask: c.Umask}
}

type Process struct {
	// exeIno is the program that it runs, denied writing (ETXTBSY).
	exeIno    atomic.Pointer[vfs.Inode]
	k         *Kernel
	builtin   func(*Thread) int // runs in place of the program; see builtinFor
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
	ran  bool // has run a program of its own since it was forked

	// Exit state.
	exiting       bool
	zombie        bool
	status        int           // wait status
	rebootSig     atomic.Int32  // the signal its end by reboot shows as (sysReboot)
	startStack    atomic.Uint64 // where argc is on the stack of its program (/proc/pid/stat)
	reaped        bool
	childEv       WaitQueue // children changed state
	sharedPending sigQueue
	// sigQ is notified when a signal is queued for the process or one of
	// its threads, for signalfd.
	sigQ        WaitQueue
	vforkDone   chan struct{}
	rlimits     map[int][2]uint64
	itimer      *time.Timer
	itimerGen   uint64        // identifies the current itimer
	itimerNext  time.Duration // when it fires next
	itimerIval  time.Duration // its interval
	cpuItimers  [2]*cpuAlarm  // ITIMER_VIRTUAL, ITIMER_PROF; under mu
	cpuLimit    *cpuAlarm     // RLIMIT_CPU; under mu
	start       time.Time
	ctty        atomic.Pointer[TTY] // controlling terminal
	cpuGone     cpuTimes            // of ended threads
	cpuKids     cpuTimes            // of children waited for
	faults      atomic.Uint64       // page faults handled
	io          ioCount
	Done        chan struct{} // closed when the process exits
	shmAtt      map[uint64]*shmSeg
	timers      *timerTable
	aio         *aioTable // Linux AIO contexts (aio.go)
	mmShared    bool      // vfork child borrowing the parent's address space
	exitSignal  int
	exitQ       WaitQueue                  // notified when Done is closed (pidfd)
	maker       atomic.Pointer[Thread]     // thread of the parent that made it; nil if gone
	deathSig    atomic.Int32               // PR_SET_PDEATHSIG
	subreaper   bool                       // PR_SET_CHILD_SUBREAPER, under mu
	undumpable  atomic.Bool                // PR_SET_DUMPABLE 0
	mounts      atomic.Pointer[vfs.Mounts] // of a mount namespace of its own; nil: all share one
	oomScoreAdj atomic.Int32               // /proc/PID/oom_score_adj; Android's OOM killer looks at it (oom.go)
	auxv        []byte
	args        [2]uint64       // where argv's strings are in memory (cmdline); 0s: not known
	tracees     map[int]*tracee // threads that threads of this one trace; under k.traceMu
	leadTrace   *tracee         // of the first thread, which ended before the others; likewise
	held        bool            // a zombie that the tracer has to wait for first; under mu
	personality uint32          // only ADDR_NO_RANDOMIZE has an effect, at exec
	initFor     *Process        // in process 1 of docker run --init, see init.go

	// Job control (see jobctl.go), under mu except stoppedFlag.
	stoppedFlag atomic.Bool   // group stop in effect
	stopCh      chan struct{} // closed by SIGCONT
	stopGen     atomic.Uint64 // counts the stops
	stopSig     atomic.Int32  // what stopped it
	stopReport  int           // stop signal not yet reported to wait (WUNTRACED)
	contReport  bool          // continue not yet reported to wait (WCONTINUED)
}

type Thread struct {
	TID   int
	P     *Process
	vcpu  *vm.VCPU
	cpu   cpuClock
	name  string // set with prctl; empty: the process's. Under P.mu
	sched sched  // under P.mu

	at dirEntry // where lookupAt or fileInode last found its result

	scratch []byte // see ioBuf

	sem osSem // osSelect's; 0 until it is used

	// fds, if set, is the thread's own descriptor table: of a thread made
	// without CLONE_FILES (debuggerd's pseudothread, which closes them all).
	fds *FDTable

	// as, if set, replaces the credentials in checks of files (access(2)).
	as *Creds

	sigmask        atomic.Uint64
	savedMask      uint64 // restored after sigsuspend/ppoll
	hasSaved       bool
	pending        sigQueue
	altSP, altSize uint64
	altFlags       int
	clearTID       uint64
	// timerSlack and defaultSlack are PR_SET_TIMERSLACK's, in nanoseconds;
	// 0 is Linux's 50 µs. bacon keeps them only: its timers have no slack.
	timerSlack, defaultSlack atomic.Uint64
	robust                   uint64
	seccomp                  atomic.Pointer[seccomp] // nil: not restricted
	trace                    atomic.Pointer[tracee]  // nil: nobody traces it

	// wake is signalled when a signal arrives so blocking syscalls return.
	wake    chan struct{}
	inGuest atomic.Bool
	exits   atomic.Uint64 // times the thread left the guest (see kickOthers)
	blocks  atomic.Uint64 // times it waited in Block (a pipe's writer streams until it does)
	noSpin  bool          // the last Block lasted longer than blockSpin (spinBlock)
	// streamPipe is the pipe that the thread last wrote to, whose reader
	// may wait for more (pipe.coalesce). Only the thread uses it.
	streamPipe *pipe
	exited     atomic.Bool

	start   vm.Regs
	exc     vm.Trap
	regsSet bool // the syscall set the full context; don't write X0
	kill    atomic.Bool
	// For restart after signal.
	restartCode uint64
	// until is when the wait of the current system call ends, see waitUntil.
	until   deadline
	resumed bool // the system call runs again although no handler ran

	snap      *threadSnap // context while stopped for a fork (under k.fz.mu)
	vforkWait *Process    // forked copy of a vfork parent: child to wait for
}

// Pending signal queue.
// sigQueue holds pending signals. mask changes only under mu, but is read
// without it: every return to the guest asks whether anything is pending,
// and almost always nothing is. A signal pushed just after such a read
// interrupts the thread, which then looks again.
type sigQueue struct {
	mu   sync.Mutex
	mask atomic.Uint64
	info []SigInfo
}

func (q *sigQueue) push(si SigInfo) {
	q.mu.Lock()
	bit := uint64(1) << (si.Signo - 1)
	m := q.mask.Load()
	if si.Signo < 32 && m&bit != 0 {
		q.mu.Unlock()
		return // standard signals don't queue
	}
	q.info = append(q.info, si)
	q.mask.Store(m | bit)
	q.mu.Unlock()
}

// pop removes the lowest pending signal not in blocked.
func (q *sigQueue) pop(blocked uint64) (SigInfo, bool) {
	if q.mask.Load()&^blocked == 0 {
		return SigInfo{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	m := q.mask.Load()
	avail := m &^ blocked
	if avail == 0 {
		return SigInfo{}, false
	}
	if sync := avail & syncSignals; sync != 0 {
		avail = sync // first what is about the current instruction
	}
	sig := bits.TrailingZeros64(avail) + 1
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
				q.mask.Store(m &^ sigBit(sig))
			}
			return si, true
		}
	}
	q.mask.Store(m &^ sigBit(sig))
	return SigInfo{Signo: sig}, true
}

// discard drops pending signals in mask.
func (q *sigQueue) discard(mask uint64) {
	if q.mask.Load()&mask == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	m := q.mask.Load()
	if m&mask == 0 {
		return
	}
	out := q.info[:0]
	for _, si := range q.info {
		if sigBit(si.Signo)&mask == 0 {
			out = append(out, si)
		}
	}
	q.info = out
	q.mask.Store(m &^ mask)
}

func (q *sigQueue) pending() uint64 { return q.mask.Load() }

// SpawnOptions describes the container's first process.
type SpawnOptions struct {
	Path     string
	Argv     []string
	Envp     []string
	Cwd      string
	UID, GID uint32
	Caps     CapSet // the bounding set
	// NoNewPrivs makes set-user-ID and file capabilities ineffective.
	NoNewPrivs bool
	Stdin      *File
	Stdout     *File
	Stderr     *File
	TTY        *TTY
	Groups     []uint32          // supplementary
	Rlimits    map[int][2]uint64 // by resource: soft, hard
	// Init puts a process 1 before the container's first process (init.go).
	Init bool
	// UnderInit makes the process a child of the container's init, as on
	// Android, where every process descends from init (adb shell's from
	// adbd): its crash_dump gives up on a crashed process whose parent is
	// 0. Without it, a process from outside has none, as with docker exec.
	UnderInit bool
}

// Spawn creates the init process.
func (k *Kernel) Spawn(o SpawnOptions) (*Process, error) {
	k.enter()
	defer k.leave()
	p := &Process{
		Done:       make(chan struct{}),
		exitSignal: SIGCHLD,
		k:          k, threads: map[int]*Thread{}, children: map[int]*Process{},
		FDs: NewFDTable(), Sig: newSigHand(), rlimits: map[int][2]uint64{}, start: time.Now(),
	}
	p.FDs.locks = &k.locks
	p.Creds = Creds{UID: o.UID, EUID: o.UID, SUID: o.UID, FSUID: o.UID, GID: o.GID, EGID: o.GID, SGID: o.GID, FSGID: o.GID}
	p.Creds.bounding, p.Creds.noNewPrivs, p.Creds.Groups = o.Caps, o.NoNewPrivs, o.Groups
	for res, l := range o.Rlimits {
		p.rlimits[res] = l
	}
	if o.UID == 0 {
		p.Creds.permitted, p.Creds.effective = o.Caps, o.Caps
	}
	p.FS = &FSContext{Root: k.Root, Cwd: k.Root, Umask: 0o022}
	if !o.Init {
		// What runs in the container from outside (bacon exec): in
		// Android's default mount namespace, with its APEXes (nil before
		// init made it, or without Android).
		k.ns.mu.Lock()
		def := k.ns.def
		k.ns.mu.Unlock()
		p.mounts.Store(def)
	}
	if o.Cwd != "" {
		w := vfs.Walker{Root: k.Root}
		if d, err := w.Lookup(k.Root, o.Cwd, true); err == nil && d.IsDir() {
			p.FS.Cwd = d
		}
	}
	if o.Init {
		if err := k.spawnInit(p, o.Argv); err != nil {
			return nil, err
		}
	}
	p.PID = k.allocID()
	p.PGID, p.SID = p.PID, p.PID
	if o.Init {
		p.parent.children[p.PID] = p
	} else if o.UnderInit {
		k.mu.Lock()
		in := k.init
		k.mu.Unlock()
		if in != nil {
			in.mu.Lock()
			if !in.exiting && !in.zombie {
				p.parent = in
				in.children[p.PID] = p
			}
			in.mu.Unlock()
		}
	}
	if o.TTY != nil {
		p.ctty.Store(o.TTY)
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
		if o.Init {
			k.dropInit(p.parent)
		} else if in := p.parent; in != nil {
			in.mu.Lock()
			delete(in.children, p.PID)
			in.mu.Unlock()
		}
		if o.TTY != nil {
			k.ptys.unlink(o.TTY)
			k.ptys.free(o.TTY)
		}
		return nil, err
	}
	if o.TTY != nil {
		o.TTY.mu.Lock()
		o.TTY.owner = p
		o.TTY.mu.Unlock()
		go k.ptys.release(o.TTY)
	}
	t.regsSet = false
	k.startThread(t)
	k.zsOnce.Do(func() { go k.zeroSweeper() })
	return p, nil
}

// startThread runs t on its own goroutine.
func (k *Kernel) startThread(t *Thread) {
	if k.throttle.on() {
		t.cpu.watch.Store(&k.alarms)
	}
	k.running.Add(1)
	k.fz.mu.Lock()
	k.fz.active++
	k.fz.mu.Unlock()
	go t.run()
}

// run is the thread's main loop on a locked OS thread with its own vCPU.
// Where the vCPU locks the thread itself while the thread has it
// (Hypervisor.framework's), a thread that has given its VP up is not
// locked: thousands of threads that wait and wake (Android's) would each
// make the Go runtime hand Ps between OS threads.
func (t *Thread) run() {
	if !t.P.k.M.LocksThreads() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	defer t.P.k.running.Done()
	defer t.P.k.leave()
	t.cpu.enter(cpuReady)
	v, err := t.P.k.M.AcquireVCPU()
	t.cpu.enter(cpuSys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bacon: thread %d: %v\n", t.TID, err)
		t.exitThread(128 + SIGKILL)
		return
	}
	t.vcpu = v
	t.attachFetch()
	defer v.Release()
	dbg := os.Getenv("BACON_DEBUG") != ""
	if dbg {
		fmt.Fprintf(os.Stderr, "thread %d got vcpu %d pc=%#x sp=%#x\n", t.TID, v.Index, t.start.Pc(), t.start.Sp())
	}
	t.loadContext(&t.start)
	if c := t.vforkWait; c != nil {
		// Forked while waiting for a vfork child: keep waiting for its copy.
		t.vforkWait = nil
		if ch := c.vforkDone; ch != nil {
			t.blockOn(ch, c, freezeVforkDone)
		}
	}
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
		if b := t.P.builtin; b != nil {
			code := b(t)
			t.P.exitGroup(code, false)
			t.exitThread(0)
			return
		}
		if v.ShouldYield() {
			// More runnable threads than VPs: let another one run.
			if err := v.Park(); err != nil {
				t.fatal(err)
				return
			}
			if t.unpark(nil) != nil {
				return
			}
		}
		as := t.P.MM
		if err := v.SetRoot(as.TTBR0()); err != nil {
			t.fatal(err)
			return
		}
		v.TLB = as
		if t.deliverSignals() {
			continue
		}
		// A freeze first: a throttled thread that it wakes would only wait
		// for the next period again, and docker pause or a checkpoint
		// with it.
		if t.P.k.fz.requested() {
			t.freezePoint(freezeUser, nil)
			if t.unpark(nil) != nil {
				return
			}
			continue
		}
		if t.P.k.throttle.gate.Load() != nil {
			if t.throttled() != nil {
				return
			}
			continue
		}
		// Publish inGuest before sampling the TLB generation: a thread that
		// changes mappings bumps the generation and then checks inGuest, so
		// either it sees us (and kicks us) or we see its new generation.
		// The same goes for a fork request (Kernel.freeze).
		t.inGuest.Store(true)
		gen := as.TLBGen.Load()
		if gen != v.FlushGen || alwaysFlush {
			flush = true
			v.FlushGen = gen
		}
		if t.kill.Load() || t.signalPending() || t.mustStop() || t.P.k.fz.requested() || t.P.k.throttle.gate.Load() != nil {
			t.inGuest.Store(false)
			continue
		}
		if t.stepping() {
			t.inGuest.Store(false)
			if t.singleStep() {
				if t.exited.Load() {
					return
				}
				continue
			}
			t.inGuest.Store(true)
		}
		fast := v.Fast()
		if fast != nil {
			t.setFast(fast)
		}
		t.cpu.enter(cpuUser)
		err := v.Run(flush, &t.exc)
		t.cpu.enter(cpuSys)
		if fast != nil {
			// What the fast path changed: system calls that it answered
			// in the guest (vm.Fast).
			t.sigmask.Store(fast.Mask())
			if a, ok := fast.TIDAddress(); ok {
				t.clearTID = a
			}
		}
		t.exits.Add(1)
		t.inGuest.Store(false)
		if !t.P.k.clock.calibrated() {
			t.P.k.clock.sample(v)
		}
		// A canceled Run may have returned before it flushed (a cancel
		// that was waiting), and v.FlushGen says that it did: the next
		// one flushes then. Flushing twice does no harm.
		if !errors.Is(err, vm.ErrCanceled) {
			flush = false
		}
		t.stepDone()
		if errors.Is(err, vm.ErrCanceled) {
			if dbg {
				fmt.Fprintf(os.Stderr, "thread %d canceled: %s"+NL, t.TID, v.DebugState())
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
		now := as.TLBGen.Load()
		if now != gen {
			t.P.kickOthers(t, as)
		}
		as.ReleasePendingAt(now)
	}
}

// oomKill counts and reports the process killed because the container's
// memory ran out, as Linux's OOM killer does in the kernel's log (Android's
// logcat -b kernel), and on bacon's standard error: else the program just
// vanishes.
func (t *Thread) oomKill() { t.P.k.reportOOM(t.P, t.comm(), uint64(t.P.MM.RSS())) }

// reportOOM counts and reports process p (comm), of rss pages, killed for
// memory.
func (k *Kernel) reportOOM(p *Process, comm string, rss uint64) {
	k.oomKills.Add(1)
	msg := fmt.Sprintf("Out of memory: Killed process %d (%s) anon-rss:%dkB; the container has %d MiB (-m)", p.PID, comm, rss*mm.PageSize/1024, k.M.Mem.Size>>20)
	if k.kmsg != nil {
		k.kmsg.add([]byte("<3>" + msg + "\n"))
	}
	fmt.Fprintln(os.Stderr, "bacon: "+msg)
}

func (t *Thread) fatal(err error) {
	fmt.Fprintf(os.Stderr, "bacon: pid %d tid %d: %v\n", t.P.PID, t.TID, err)
	t.P.exitGroup(128+SIGKILL, true)
	t.exitThread(0)
}

// loadContext writes a full register context into the vCPU.
func (t *Thread) loadContext(r *vm.Regs) {
	if err := t.vcpu.SetRegs(r); err != nil {
		t.fatal(err)
	}
}

// handleException processes one trap. Returns true if the thread is gone.
func (t *Thread) handleException() bool {
	e := &t.exc
	switch e.Kind {
	case vm.TrapSyscall:
		t.regsSet = false
		ret, run := uint64(0), true
		if tr := t.trace.Load(); tr != nil {
			ret, run = t.traceEnter(tr)
		}
		if run {
			a := e.Args
			ret = t.syscall(e.Nr, a[0], a[1], a[2], a[3], a[4], a[5])
		}
		t.resumed = false
		if t.exited.Load() {
			return true
		}
		if !t.regsSet {
			switch ret {
			case errno(ERESTARTSYS), errno(ERESTARTNOINTR), errno(ERESTARTNOHAND):
				// Interrupted: if a handler runs, decide restart in signal delivery.
				t.restartCode = ret
			}
			if err := t.vcpu.ReturnSyscall(e, ret); err != nil {
				t.fatal(err)
				return true
			}
		}
		if tr := t.trace.Load(); tr != nil {
			t.traceLeave(tr, ret)
		}
		return false
	case vm.TrapPageFault, vm.TrapSegv:
		r := mm.FaultSegv
		if e.Kind == vm.TrapPageFault {
			t.reserveMemory()
			r = t.P.MM.HandleFault(e.Addr, e.Write, e.Exec)
		}
		if k := t.P.k; k.Trace != nil && k.TraceFaults {
			fmt.Fprintf(k.Trace, "[%d] fault pc=%#x addr=%#x write=%v exec=%v -> %d (%s)\n", t.TID, e.PC, e.Addr, e.Write, e.Exec, r, e.Info())
		}
		switch r {
		case mm.FaultHandled:
			t.P.faults.Add(1)
		case mm.FaultAccess:
			t.forceSignal(SigInfo{Signo: SIGSEGV, Code: 2, Addr: e.Addr, Sync: true})
		case mm.FaultOOM:
			if t.waitForMemory() {
				break // the fault again
			}
			t.oomKill()
			t.forceSignal(SigInfo{Signo: SIGKILL})
		default:
			t.traceSegv(e.Addr)
			t.forceSignal(SigInfo{Signo: SIGSEGV, Code: trapCode(e, 1), Addr: e.Addr, Sync: true})
		}
		return t.resume()
	case vm.TrapAlignment:
		t.forceSignal(SigInfo{Signo: SIGBUS, Code: 1, Addr: e.Addr, Sync: true})
	case vm.TrapBreakpoint:
		t.forceSignal(SigInfo{Signo: SIGTRAP, Code: trapCode(e, 1), Addr: e.Addr, Sync: true})
	case vm.TrapFPE:
		t.forceSignal(SigInfo{Signo: SIGFPE, Code: trapCode(e, 0), Addr: e.Addr, Sync: true})
	default:
		if t.P.k.Trace != nil {
			fmt.Fprintf(t.P.k.Trace, "[%d] exception kind=%d pc=%#x %s\n", t.TID, e.Kind, e.PC, e.Info())
		}
		t.forceSignal(SigInfo{Signo: SIGILL, Code: 1, Addr: e.Addr, Sync: true})
	}
	return t.resume()
}

// trapCode is the trap's si_code, or def if the architecture set none.
func trapCode(e *vm.Trap, def int32) int32 {
	if e.Code != 0 {
		return e.Code
	}
	return def
}

// resume returns to user mode at the trapping instruction (signal
// delivery, if any, redirects it afterwards).
func (t *Thread) resume() bool {
	if t.exited.Load() {
		return true
	}
	if err := t.vcpu.Resume(&t.exc); err != nil {
		t.fatal(err)
		return true
	}
	return false
}

// exitThread terminates the calling thread.
func (t *Thread) exitThread(code int) {
	if t.exited.Swap(true) {
		return
	}
	t.stopStream()
	p := t.P
	k := p.k
	t.dropTracees()
	t.releaseRobust()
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
	p.cpuGone = p.cpuGone.add(t.cpu.read())
	last := len(p.threads) == 0
	status := code << 8
	if p.exiting {
		status = p.status
	}
	p.status = status
	p.mu.Unlock()
	k.alarms.drop(p, t)
	if t.fds != nil {
		t.fds.Release()
	}
	if t.sem != 0 {
		t.sem.release()
	}
	t.traceEnd(status)
	p.exitQ.Notify() // pidfds of the thread (PIDFD_THREAD)
	if last {
		p.exit()
	} else {
		t.threadGone()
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
		if sig := p.rebootSig.Load(); sig != 0 && status == SIGKILL {
			status = int(sig) // reboot: the signal it stands for (sysReboot)
		}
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
	p.leaveTTY(true)
	p.detachAllShm()
	p.undoSems()
	p.forgetMQs()
	p.stopTimers()
	p.dropAIO()
	k.alarms.drop(p, nil)
	p.setExeIno(nil)
	if !p.mmShared {
		p.MM.Release()
	} else {
		k.mmBorrowers.Add(-1)
	}
	if p.itimer != nil {
		p.itimer.Stop()
	}
	if p.vforkDone != nil {
		close(p.vforkDone)
		p.vforkDone = nil
	}
	p.giveAway()
	p.mu.Lock()
	parent := p.parent
	p.held = p.tracedByOther(parent)
	p.zombie = true
	status, held := p.status, p.held
	p.mu.Unlock()
	if p.ran { // subshells and the like would only add noise
		winevent.ProcessExited(&k.Events, p.PID, p.Exe, status>>8&0xff, status&0x7f)
	}
	close(p.Done)
	p.exitQ.Notify()
	k.cgroupChanged()
	k.mu.Lock()
	initp := k.init
	k.mu.Unlock()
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
	if held {
		p.tellTracer(status)
	} else {
		p.traceDone()
		if parent != nil {
			p.tellExit(parent)
		} else {
			p.reap()
		}
	}
	if initp != nil && initp.initFor == p {
		initp.endInit(status)
	}
}

func (p *Process) reap() {
	k := p.k
	p.mu.Lock()
	p.reaped = true
	parent := p.parent
	p.mu.Unlock()
	p.exitQ.Notify() // pidfds hang up
	if parent != nil {
		parent.mu.Lock()
		delete(parent.children, p.PID)
		parent.mu.Unlock()
	}
	cpu := p.cpuTimes() // final: its threads are gone
	k.mu.Lock()
	if k.procs[p.PID] == p {
		delete(k.procs, p.PID)
		k.cpuGone = k.cpuGone.add(cpu)
	}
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
	return t.kill.Load() || t.signalPending() || t.trace.Load() != nil && t.mustStop()
}

// Block waits on any of chans or a wake. It returns EINTR if a signal
// arrived, nil if a channel fired, ETIMEDOUT on timeout (<0 = forever).
//
// nil may also be a spurious wake: t.wake can hold a token from a signal that
// was handled, or is blocked, by now (a SIGCHLD that came while wait4 was
// returning; the token even survives execve). Callers must check what they
// wait for again and call Block again.
func (t *Thread) Block(ch <-chan struct{}, timeout time.Duration) error {
	t.blocks.Add(1)
	t.stopStream()
	if t.Interrupted() {
		return EINTR
	}
	start := time.Now()
	defer func() { t.noSpin = time.Since(start) > blockSpin }()
	if t.spinBlock(ch, timeout) {
		return nil
	}
	var tc <-chan time.Time
	var tm *time.Timer
	var end time.Duration
	if timeout >= 0 {
		end = monotonicAfter(timeout)
		tm = time.NewTimer(timeout)
		defer tm.Stop()
		tc = tm.C
	}
	want := t.P.k.M.VPWanted()
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	for {
		var got int
		if haveOSSem && t.vcpu != nil && t.vcpu.OnLockedThread() {
			got = t.osSelect(ch, tc, want)
		} else {
			got = t.chanSelect(ch, tc, want)
		}
		switch got {
		case 0:
			return t.unpark(nil)
		case 1:
			if t.P.k.fz.requested() && !t.Interrupted() {
				// A fork: stop here, then keep waiting. The copy of this
				// thread runs the system call again.
				t.freezePoint(freezeSyscall, nil)
				continue
			}
			if t.Interrupted() {
				return t.unpark(EINTR)
			}
			return t.unpark(nil)
		case 2:
			// Go's timers go by a coarse clock and may be early by a step
			// of it. The guest can see that.
			if left := end - monotonicNow(); left > 0 {
				tm.Reset(left)
				continue
			}
			return t.unpark(ETIMEDOUT)
		case 3:
			// Another thread needs a VP; ours is idle.
			want = nil
			if err := t.vcpu.Park(); err != nil {
				t.fatal(err)
				return EINTR
			}
		}
	}
}

// chanSelect waits for ch (0), a wake (1), tc (2) or want (3), and says
// which came.
func (t *Thread) chanSelect(ch <-chan struct{}, tc <-chan time.Time, want <-chan struct{}) int {
	select {
	case <-ch:
		return 0
	case <-t.wake:
		return 1
	case <-tc:
		return 2
	case <-want:
		return 3
	}
}

// osSelect is chanSelect for a thread locked to its OS thread (its vCPU's).
// Such a goroutine that sleeps in Go makes the runtime hand its P to another
// OS thread, and take it back from that one when the goroutine is woken: two
// switches of OS threads each way, which took most of the CPU of an Android
// that waits and wakes all the time. Here a goroutine of its own waits on
// the channels and the thread sleeps on a semaphore, which wakes it
// directly.
func (t *Thread) osSelect(ch <-chan struct{}, tc <-chan time.Time, want <-chan struct{}) int {
	if t.sem == 0 {
		t.sem = newOSSem()
	}
	got := make(chan int, 1)
	go func() {
		got <- t.chanSelect(ch, tc, want)
		t.sem.signal()
	}()
	t.sem.wait()
	return <-got
}

// setFast tells the guest's fast path of system calls (vm.Fast) what it
// answers with. Traced threads (by bacon or by a debugger) have none: every
// system call is shown. Neither have those with seccomp filters, which decide
// about every one.
func (t *Thread) setFast(f *vm.Fast) {
	p := t.P
	c := p.Creds
	f.Set(p.k.Trace == nil && t.seccomp.Load() == nil && t.trace.Load() == nil, vm.FastIDs{
		PID: uint64(p.PID), TID: uint64(t.TID),
		UID: uint64(c.UID), EUID: uint64(c.EUID), GID: uint64(c.GID), EGID: uint64(c.EGID),
	}, t.sigmask.Load(), t.pending.pending()|p.sharedPending.pending())
}

// blockSpin is how long Block polls before it sleeps. A thread that sleeps
// in Go and is woken from another core takes some ten microseconds to run
// again here; a request and its answer over a pipe took two of those.
const blockSpin = 50 * time.Microsecond

// spinBlock polls ch for up to blockSpin, if the thread's last Block was
// that short too: threads that answer each other quickly keep doing so,
// and one that waited long does not spin until it waits briefly again.
// It reports whether ch fired. Anything else (a signal, a fork, a VP that
// another thread wants) is left to Block's loop.
func (t *Thread) spinBlock(ch <-chan struct{}, timeout time.Duration) bool {
	if t.noSpin || timeout == 0 || t.P.k.M.Starving() {
		return false
	}
	start := time.Now()
	for i := 0; ; i++ {
		select {
		case <-ch:
			return true
		default:
		}
		if len(t.wake) > 0 {
			return false
		}
		if i&31 == 31 {
			if d := time.Since(start); d > blockSpin || timeout > 0 && d > timeout {
				return false
			}
		}
	}
}

// unpark gets the thread a VP again after Block gave it up, and returns err.
func (t *Thread) unpark(err error) error {
	if t.vcpu.Parked() {
		defer t.cpu.enter(t.cpu.enter(cpuReady))
	}
	if e := t.vcpu.Unpark(); e != nil {
		t.fatal(e)
		return EINTR
	}
	return err
}

// blockOn waits for ch, the vfork child's completion, without being
// interruptible, lending the VP to other threads meanwhile: the awaited child
// may need it.
//
// kind is the freeze point it is: freezeVfork in the vfork system call,
// freezeVforkDone after it (a forked copy of a vfork parent, see run).
func (t *Thread) blockOn(ch <-chan struct{}, child *Process, kind int) {
	want := t.P.k.M.VPWanted()
	defer t.cpu.enter(t.cpu.enter(cpuIdle))
	for {
		select {
		case <-ch:
			t.unpark(nil)
			return
		case <-want:
			want = nil
			if err := t.vcpu.Park(); err != nil {
				t.fatal(err)
				return
			}
		case <-t.wake:
			if t.P.k.fz.requested() {
				t.freezePoint(kind, child)
			}
		}
	}
}

// Unsupported records an unimplemented feature once.
func (k *Kernel) Unsupported(what string) {
	if _, loaded := k.unsupported.LoadOrStore(what, true); !loaded && k.Trace != nil {
		fmt.Fprintf(k.Trace, "bacon: unsupported: %s\n", what)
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
	type target struct {
		t     *Thread
		exits uint64
	}
	var ts []target
	add := func(threads map[int]*Thread) {
		for _, t := range threads {
			if t == self || t.P.MM != as {
				continue
			}
			// Sample exits first: if it is stale, the thread has left since.
			if n := t.exits.Load(); t.inGuest.Load() {
				ts = append(ts, target{t, n})
			}
		}
	}
	if as == p.MM && k.mmBorrowers.Load() == 0 {
		// Only p's threads can run in it: not all of the container's
		// (thousands under Android) for each munmap.
		p.mu.Lock()
		add(p.threads)
		p.mu.Unlock()
	} else {
		k.mu.Lock()
		add(k.threads)
		k.mu.Unlock()
	}
	// Wait until each one has really left the guest once; cancel is retried
	// because a cancel issued just before WHvRunVirtualProcessor may be lost.
	// Having left once is enough: the caller bumped TLBGen already, so the
	// thread flushes before it re-enters. Waiting for inGuest alone would
	// starve, since a spinning thread re-enters faster than we can sample.
	for _, w := range ts {
		t := w.t
		for i := 0; t.inGuest.Load() && t.exits.Load() == w.exits; i++ {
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
	k.endPause()
}

// KillGroup kills every process in p's process group and waits for them to
// end. p must come from Spawn, which makes it a group leader.
func (k *Kernel) KillGroup(p *Process) {
	for {
		var live []*Process
		k.mu.Lock()
		for _, q := range k.procs {
			if q == p || q.PGID == p.PID {
				live = append(live, q)
			}
		}
		k.mu.Unlock()
		n := 0
		for _, q := range live {
			select {
			case <-q.Done: // zombie
				continue
			default:
			}
			n++
			q.exitGroup(SIGKILL, true)
		}
		if n == 0 {
			<-p.Done
			return
		}
		// Look again: a member may just have been forking.
		time.Sleep(time.Millisecond)
	}
}

// Processes returns a snapshot for docker top/ps.
func (k *Kernel) Processes() []ProcInfo {
	k.mu.Lock()
	ps := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		ps = append(ps, p)
	}
	k.mu.Unlock()
	var out []ProcInfo
	for _, p := range ps {
		ppid := 0
		p.mu.Lock()
		if p.parent != nil {
			ppid = p.parent.PID
		}
		threads, as := len(p.threads), p.MM
		if p.zombie {
			as = nil
		}
		p.mu.Unlock()
		i := ProcInfo{
			PID: p.PID, PPID: ppid, UID: p.Creds.UID, Cmd: strings.Join(p.Argv, " "),
			Start: p.start, CPU: p.cpuTimes().total(),
			Name: p.Comm, State: string(p.state(nil)), Threads: threads,
			ReadBytes: p.io.filesRead.bytes.Load(), WriteBytes: p.io.filesWrite.bytes.Load(),
		}
		if as != nil {
			i.RSS = uint64(as.RSS()) * mm.PageSize
		}
		if p.FDs != nil {
			i.Files = len(p.FDs.List())
		}
		out = append(out, i)
	}
	return out
}

type ProcInfo struct {
	PID, PPID int
	UID       uint32
	Cmd       string
	Start     time.Time
	CPU       time.Duration

	Name                  string
	State                 string // like in /proc/<pid>/stat
	Threads, Files        int    // Files: open descriptors
	RSS                   uint64 // bytes
	ReadBytes, WriteBytes uint64 // of files
}

var alwaysFlush = os.Getenv("BACON_ALWAYS_FLUSH") != ""
