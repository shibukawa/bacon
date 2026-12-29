package kernel

// /dev/binder, /dev/hwbinder and /dev/vndbinder: Android's IPC, the
// protocol of Linux's binder driver (version 8, 64-bit). Each open is a
// binder process; it maps a receive buffer, into which the kernel copies the
// transactions sent to it, and talks to the driver with BINDER_WRITE_READ:
// commands (BC_*) to write, returns (BR_*) to read.
//
// Objects in a transaction are translated on the way: a local object
// (binder) becomes a handle in the receiver, a handle to an object of the
// receiver becomes the object again, file descriptors are installed in the
// receiver, buffers (scatter-gather, for HIDL) are copied after the data.
// The kernel counts the references of the processes to each node and tells
// its owner when the first and the last go (BR_ACQUIRE, BR_RELEASE...), so
// that the owner keeps the object while others refer to it.
//
// One lock per device guards all of its state, as in early Linux.

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	binderMinor = 60 // binder; hwbinder and vndbinder follow (misc, major 10)

	binderProtocol = 8
	binderMaxBuf   = 4 << 20

	binderWriteRead         = 0xc0306201
	binderSetIdleTimeout    = 0x40086203
	binderSetMaxThreads     = 0x40046205
	binderSetIdlePriority   = 0x40046206
	binderSetContextMgr     = 0x40046207
	binderThreadExit        = 0x40046208
	binderVersion           = 0xc0046209
	binderGetNodeDebugInfo  = 0xc018620b
	binderGetNodeInfoForRef = 0xc018620c
	binderSetContextMgrExt  = 0x4018620d
	binderFreeze            = 0x400c620e
	binderGetFrozenInfo     = 0xc00c620f
	binderEnableOnewaySpam  = 0x40046210
	binderGetExtendedError  = 0xc00c6211

	bcTransaction    = 0x40406300
	bcReply          = 0x40406301
	bcAcquireResult  = 0x40046302
	bcFreeBuffer     = 0x40086303
	bcIncrefs        = 0x40046304
	bcAcquire        = 0x40046305
	bcRelease        = 0x40046306
	bcDecrefs        = 0x40046307
	bcIncrefsDone    = 0x40106308
	bcAcquireDone    = 0x40106309
	bcAttemptAcquire = 0x4008630a
	bcRegisterLooper = 0x630b
	bcEnterLooper    = 0x630c
	bcExitLooper     = 0x630d
	bcRequestDeath   = 0x400c630e
	bcClearDeath     = 0x400c630f
	bcDeadBinderDone = 0x40086310
	bcTransactionSG  = 0x40486311
	bcReplySG        = 0x40486312

	brError               = 0x80047200
	brTransactionSecCtx   = 0x80487202
	brTransaction         = 0x80407202
	brReply               = 0x80407203
	brDeadReply           = 0x7205
	brTransactionComplete = 0x7206
	brIncrefs             = 0x80107207
	brAcquire             = 0x80107208
	brRelease             = 0x80107209
	brDecrefs             = 0x8010720a
	brNoop                = 0x720c
	brSpawnLooper         = 0x720d
	brDeadBinder          = 0x8008720f
	brClearDeathDone      = 0x80087210
	brFailedReply         = 0x7211

	binderTypeBinder     = 0x73622a85
	binderTypeWeakBinder = 0x77622a85
	binderTypeHandle     = 0x73682a85
	binderTypeWeakHandle = 0x77682a85
	binderTypeFD         = 0x66642a85
	binderTypeFDA        = 0x66646185
	binderTypePtr        = 0x70742a85

	tfOneWay            = 0x01
	flatTxnSecurityCtx  = 0x1000
	bufferFlagHasParent = 0x01

	looperRegistered = 1
	looperEntered    = 2
	looperExited     = 4

	btdSize = 64 // struct binder_transaction_data
)

var binderNames = [...]string{"binder", "hwbinder", "vndbinder"}

// binderDevice is one of the devices: a separate world of nodes, with a
// context manager of its own (servicemanager, hwservicemanager...).
type binderDevice struct {
	k    *Kernel
	name string
	mu   sync.Mutex
	mgr  *binderNode
}

// binderProc is an open of a device.
type binderProc struct {
	dev                            *binderDevice
	pid                            int
	as                             *mm.AddressSpace
	buf                            *mm.SharedObject // the receive buffer, once mapped
	bufSize                        uint64
	bufVA                          uint64 // where the process mapped it, found on first use
	bufs                           []*binderBuffer
	nodes                          map[uint64]*binderNode
	refs                           map[uint32]*binderRef
	byNode                         map[*binderNode]*binderRef
	threads                        map[int]*binderThread
	todo                           []*binderWork
	delivered                      map[uint64]*binderDeath // BR_DEAD_BINDERs read, by cookie, until BC_DEAD_BINDER_DONE
	waiting                        []*binderThread         // looper threads waiting for work of the process
	maxThreads, requested, started int
	dead                           bool
	q                              WaitQueue
}

type binderThread struct {
	proc   *binderProc
	tid    int
	todo   []*binderWork
	stack  *binderTxn // the transactions it sent or handles, innermost first
	looper int
	wake   chan struct{}
	// needReturn makes the thread's read return without work, set by a
	// close of a descriptor of the process (Flush), until its ioctl ends.
	needReturn bool
}

type binderNode struct {
	proc                   *binderProc // owner; nil once it has gone
	ptr, cookie            uint64
	flags                  uint32
	strongRefs, nrefs      int // refs with strong counts, all refs
	localStrong, localWeak int // held by buffers in flight, or forever (manager)
	hasStrong, hasWeak     bool
	// BR_ACQUIRE or BR_INCREFS was sent and its _DONE has not come: no
	// BR_RELEASE or BR_DECREFS until it does, or another thread of the
	// owner could take the object's last count before it got the first.
	pendingStrong, pendingWeak bool
	// Transactions in flight to the node: they keep its owner from being
	// told to let go of it (as Linux's local strong ref of the buffer),
	// without making it acquire it.
	txnRefs   int
	refs      map[*binderRef]struct{}
	asyncBusy bool
	asyncTodo []*binderWork
}

type binderRef struct {
	proc         *binderProc
	node         *binderNode
	desc         uint32
	strong, weak int
	death        *binderDeath
}

type binderDeath struct {
	cookie  uint64
	sent    bool // BR_DEAD_BINDER is queued or was read
	done    bool // BC_DEAD_BINDER_DONE came for it
	cleared bool // BC_CLEAR_DEATH_NOTIFICATION came between the two
}

// binderBuffer is a part of a receive buffer holding one transaction.
type binderBuffer struct {
	off, size            uint64
	dataSize, offsetSize uint64
	holds                []binderHold
	node                 *binderNode // target of a one-way transaction
	async, delivered     bool
}

// binderHold is a count that a buffer in flight holds on a ref or a node
// (or, with txn, the node it is sent to).
type binderHold struct {
	ref    *binderRef
	node   *binderNode
	strong bool
	txn    bool
}

type binderTxn struct {
	from                 *binderThread // sync sender; nil for one-way
	to                   *binderProc
	toThread             *binderThread
	node                 *binderNode // target; nil in replies
	code, flags          uint32
	pid, euid            uint32
	buf                  *binderBuffer
	secctx               uint64 // address of the sender's context, or 0
	fds                  []binderFD
	fromParent, toParent *binderTxn
	reply                bool
}

// binderFD is a file in flight and where its number goes in the buffer.
type binderFD struct {
	off uint64
	f   *File
}

// binderWork is a return waiting to be read: a transaction or a reply, or
// a simple command with its argument.
type binderWork struct {
	cmd         uint32
	txn         *binderTxn
	ptr, cookie uint64
	death       *binderDeath // of a BR_DEAD_BINDER
}

var (
	ble         = binary.LittleEndian
	binderDebug = os.Getenv("BACON_TRACE_BINDER") != ""
)

// binderTrace prints a command or a return, with BACON_TRACE_BINDER.
func binderTrace(pr *binderProc, tid int, dir string, cmd uint32, args ...any) {
	if binderDebug {
		fmt.Fprintf(os.Stderr, "binder %s %d/%d %s %#x %v\n", pr.dev.name, pr.pid, tid, dir, cmd, args)
	}
}

func align8(n uint64) uint64 { return (n + 7) &^ 7 }

// setupBinder creates the device nodes.
func (k *Kernel) setupBinder(dev *vfs.Inode) {
	for i, name := range binderNames {
		k.binders[i] = &binderDevice{k: k, name: name}
		n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
		n.Rdev = vfs.Mkdev(10, uint32(binderMinor+i))
		dev.SetChild(name, n)
	}
}

// openBinder opens the device of a minor number, or reports that it is none.
func (t *Thread) openBinder(major, minor uint32) (FileOps, bool) {
	k := t.P.k
	if major != 10 || minor < binderMinor || minor >= binderMinor+uint32(len(binderNames)) || k.binders[0] == nil {
		return nil, false
	}
	return &binderProc{
		dev: k.binders[minor-binderMinor], pid: t.P.PID, as: t.P.MM,
		nodes: map[uint64]*binderNode{}, refs: map[uint32]*binderRef{}, byNode: map[*binderNode]*binderRef{},
		threads: map[int]*binderThread{},
	}, true
}

func (pr *binderProc) Read(*Thread, *File, []byte) (int, error)         { return 0, EINVAL }
func (pr *binderProc) Write(*Thread, *File, []byte) (int, error)        { return 0, EINVAL }
func (pr *binderProc) Pread(*Thread, *File, []byte, int64) (int, error) { return 0, EINVAL }
func (pr *binderProc) Pwrite(*Thread, *File, []byte, int64) (int, error) {
	return 0, EINVAL
}
func (pr *binderProc) Seek(*File, int64, int) (int64, error) { return 0, ESPIPE }
func (pr *binderProc) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFCHR | 0o666, Nlink: 1, Blksize: 4096}, nil
}
func (pr *binderProc) Queue() *WaitQueue { return &pr.q }

// Readiness reports work for the process or any of its threads: a thread
// that polls (servicemanager's looper) then reads it.
func (pr *binderProc) Readiness(mask uint32) uint32 {
	pr.dev.mu.Lock()
	defer pr.dev.mu.Unlock()
	work := len(pr.todo) > 0
	for _, th := range pr.threads {
		work = work || len(th.todo) > 0
	}
	if work {
		return mask & (POLLIN | POLLRDNORM)
	}
	return 0
}

// Mmap maps the receive buffer, once.
func (pr *binderProc) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	d := pr.dev
	d.mu.Lock()
	defer d.mu.Unlock()
	if pr.buf != nil {
		return nil, 0, EBUSY
	}
	if off != 0 {
		return nil, 0, EINVAL
	}
	pr.buf = mm.NewSharedObject(d.k.M.Mem, nil)
	pr.bufSize = min(length, binderMaxBuf)
	return pr.buf, 0, nil
}

// va is the address of the receive buffer in the process.
func (pr *binderProc) va() uint64 {
	if pr.bufVA == 0 && pr.buf != nil {
		for _, v := range pr.as.VMAs() {
			if v.Shared == pr.buf {
				pr.bufVA = v.Start - v.Off
				break
			}
		}
	}
	return pr.bufVA
}

// thread is the binder state of t, made on first use.
func (pr *binderProc) thread(t *Thread) *binderThread {
	th := pr.threads[t.TID]
	if th == nil {
		th = &binderThread{proc: pr, tid: t.TID, wake: make(chan struct{}, 1)}
		pr.threads[t.TID] = th
	}
	return th
}

func (th *binderThread) signal() {
	select {
	case th.wake <- struct{}{}:
	default:
	}
}

// enqueue queues work for any thread of the process and wakes one that
// waits for it.
func (pr *binderProc) enqueue(w *binderWork) {
	pr.todo = append(pr.todo, w)
	if len(pr.waiting) > 0 {
		th := pr.waiting[0]
		pr.waiting = pr.waiting[1:]
		th.signal()
	}
	pr.q.Notify()
}

// enqueue queues work for the thread itself.
func (th *binderThread) enqueue(w *binderWork) {
	th.todo = append(th.todo, w)
	th.signal()
	th.proc.q.Notify()
}

func (pr *binderProc) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	d := pr.dev
	as := t.P.MM
	defer func() {
		// As Linux at the end of binder_ioctl: a close asks each thread
		// to come back once.
		d.mu.Lock()
		if th := pr.threads[t.TID]; th != nil {
			th.needReturn = false
		}
		d.mu.Unlock()
	}()
	switch cmd {
	case binderWriteRead:
		return 0, pr.writeRead(t, f, arg)
	case binderVersion:
		var b [4]byte
		ble.PutUint32(b[:], binderProtocol)
		return 0, as.CopyOut(arg, b[:])
	case binderSetMaxThreads:
		var b [4]byte
		if err := as.CopyIn(arg, b[:]); err != nil {
			return 0, EFAULT
		}
		d.mu.Lock()
		pr.maxThreads = int(ble.Uint32(b[:]))
		d.mu.Unlock()
		return 0, nil
	case binderSetContextMgr, binderSetContextMgrExt:
		var ptr, cookie uint64
		var flags uint32
		if cmd == binderSetContextMgrExt {
			var b [24]byte // struct flat_binder_object
			if err := as.CopyIn(arg, b[:]); err != nil {
				return 0, EFAULT
			}
			flags, ptr, cookie = ble.Uint32(b[4:]), ble.Uint64(b[8:]), ble.Uint64(b[16:])
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.mgr != nil && d.mgr.proc != nil {
			return 0, EBUSY
		}
		n := pr.node(ptr, cookie, flags)
		// The manager is never released.
		n.localStrong, n.localWeak, n.hasStrong, n.hasWeak = 1, 1, true, true
		d.mgr = n
		return 0, nil
	case binderThreadExit:
		d.mu.Lock()
		if th := pr.threads[t.TID]; th != nil {
			pr.threadGone(th)
			delete(pr.threads, t.TID)
		}
		d.mu.Unlock()
		return 0, nil
	case binderGetNodeInfoForRef:
		var b [24]byte // handle, strong_count, weak_count, reserved
		if err := as.CopyIn(arg, b[:]); err != nil {
			return 0, EFAULT
		}
		d.mu.Lock()
		if d.mgr == nil || d.mgr.proc != pr {
			d.mu.Unlock()
			return 0, EPERM
		}
		r := pr.refs[ble.Uint32(b[:])]
		if r == nil {
			d.mu.Unlock()
			return 0, EINVAL
		}
		n := r.node
		ble.PutUint32(b[4:], uint32(n.strongRefs+n.localStrong))
		ble.PutUint32(b[8:], uint32(n.nrefs+n.localWeak))
		d.mu.Unlock()
		return 0, as.CopyOut(arg, b[:])
	case binderGetNodeDebugInfo:
		var b [24]byte // ptr, cookie, has_strong_ref, has_weak_ref
		if err := as.CopyIn(arg, b[:]); err != nil {
			return 0, EFAULT
		}
		after := ble.Uint64(b[:])
		clear(b[:])
		d.mu.Lock()
		var next *binderNode
		for _, n := range pr.nodes {
			if n.ptr > after && (next == nil || n.ptr < next.ptr) {
				next = n
			}
		}
		if next != nil {
			ble.PutUint64(b[0:], next.ptr)
			ble.PutUint64(b[8:], next.cookie)
			if next.hasStrong {
				ble.PutUint32(b[16:], 1)
			}
			if next.hasWeak {
				ble.PutUint32(b[20:], 1)
			}
		}
		d.mu.Unlock()
		return 0, as.CopyOut(arg, b[:])
	case binderGetExtendedError:
		var b [12]byte
		return 0, as.CopyOut(arg, b[:])
	case binderSetIdleTimeout, binderSetIdlePriority, binderEnableOnewaySpam:
		return 0, nil
	case binderFreeze, binderGetFrozenInfo:
		return 0, EINVAL
	}
	return 0, ENOTTY
}

// writeRead is BINDER_WRITE_READ: the commands first, then the returns.
func (pr *binderProc) writeRead(t *Thread, f *File, arg uint64) error {
	as := t.P.MM
	var b [48]byte // struct binder_write_read
	if err := as.CopyIn(arg, b[:]); err != nil {
		return EFAULT
	}
	wsize, wdone, wbuf := ble.Uint64(b[0:]), ble.Uint64(b[8:]), ble.Uint64(b[16:])
	rsize, rdone, rbuf := ble.Uint64(b[24:]), ble.Uint64(b[32:]), ble.Uint64(b[40:])
	binderTrace(pr, t.TID, "IO", 0, wdone, wsize, rdone, rsize)
	var err error
	if wsize > 0 {
		err = pr.write(t, wbuf, wsize, &wdone)
	}
	if err == nil && rsize > 0 {
		err = pr.read(t, f, rbuf, rsize, &rdone)
	}
	ble.PutUint64(b[8:], wdone)
	ble.PutUint64(b[32:], rdone)
	if as.CopyOut(arg, b[:]) != nil {
		return EFAULT
	}
	if err != nil {
		binderTrace(pr, t.TID, "ERR", 0, err, wdone, wsize, rdone, rsize)
	}
	return err
}

// write runs the commands in [buf+*done, buf+size).
func (pr *binderProc) write(t *Thread, buf, size uint64, done *uint64) error {
	d := pr.dev
	as := t.P.MM
	var arg [72]byte
	for *done < size {
		var c [4]byte
		if as.CopyIn(buf+*done, c[:]) != nil {
			return EFAULT
		}
		cmd := ble.Uint32(c[:])
		n := uint64(cmd>>16) & 0x3fff
		if n > uint64(len(arg)) || *done+4+n > size {
			return EINVAL
		}
		if as.CopyIn(buf+*done+4, arg[:n]) != nil {
			return EFAULT
		}
		*done += 4 + n
		binderTrace(pr, t.TID, "BC", cmd, arg[:n])
		var files []*File // dropped after the lock: closing may come back here
		d.mu.Lock()
		th := pr.thread(t)
		var err error
		switch cmd {
		case bcTransaction, bcReply, bcTransactionSG, bcReplySG:
			var sg uint64
			if cmd == bcTransactionSG || cmd == bcReplySG {
				sg = ble.Uint64(arg[btdSize:])
			}
			reply := cmd == bcReply || cmd == bcReplySG
			// A failed one has its error queued for the thread, which reads
			// it first; the commands after it are still run (see below).
			files, _ = pr.transact(t, th, arg[:btdSize], sg, reply)
		case bcFreeBuffer:
			pr.freeBuffer(th, ble.Uint64(arg[:]))
		case bcIncrefs, bcAcquire, bcRelease, bcDecrefs:
			pr.refCmd(th, cmd, ble.Uint32(arg[:]))
		case bcIncrefsDone, bcAcquireDone:
			// The owner has taken the count: its release may follow.
			if n := pr.nodes[ble.Uint64(arg[:])]; n != nil && n.cookie == ble.Uint64(arg[8:]) {
				if cmd == bcAcquireDone {
					n.pendingStrong = false
				} else {
					n.pendingWeak = false
				}
				d.update(n, nil)
			}
		case bcDeadBinderDone:
			pr.deadBinderDone(th, ble.Uint64(arg[:]))
		case bcAcquireResult:
		case bcAttemptAcquire:
			err = EINVAL
		case bcRegisterLooper:
			if pr.requested > 0 {
				pr.requested--
				pr.started++
			}
			th.looper |= looperRegistered
		case bcEnterLooper:
			th.looper |= looperEntered
		case bcExitLooper:
			th.looper |= looperExited
		case bcRequestDeath:
			r := pr.refs[ble.Uint32(arg[:])]
			if r != nil && r.death == nil {
				r.death = &binderDeath{cookie: ble.Uint64(arg[4:])}
				if r.node.proc == nil {
					r.death.sent = true
					pr.enqueue(&binderWork{cmd: brDeadBinder, cookie: r.death.cookie, death: r.death})
				}
			}
		case bcClearDeath:
			pr.clearDeath(th, pr.refs[ble.Uint32(arg[:])], ble.Uint64(arg[4:]))
		default:
			err = EINVAL
		}
		d.mu.Unlock()
		for _, f := range files {
			f.DecRef()
		}
		if err != nil {
			return err
		}
		// libbinder takes a write that succeeds without consuming all of its
		// commands for a broken driver and aborts ("Driver did not consume
		// write buffer"): system_server did, replying to a process that had
		// just died, with the releases of its references after the reply.
	}
	return nil
}

// The end of a death notification, as Linux has it. libbinder keeps the
// proxy (the cookie) alive until BR_CLEAR_DEATH_NOTIFICATION_DONE, and runs
// a BR_DEAD_BINDER on the proxy as it is, until BC_DEAD_BINDER_DONE. A clear
// that comes after the death was sent waits for that done: else the proxy
// could be freed between the read of BR_DEAD_BINDER and its obituary, which
// then locks a destroyed mutex (the Codec2 HAL aborted so when its client
// was killed).

// clearDeath handles BC_CLEAR_DEATH_NOTIFICATION of r's notification.
func (pr *binderProc) clearDeath(th *binderThread, r *binderRef, cookie uint64) {
	if r == nil || r.death == nil || r.death.cookie != cookie {
		return
	}
	dt := r.death
	r.death = nil
	if dt.sent && !dt.done {
		dt.cleared = true // BC_DEAD_BINDER_DONE answers it
		return
	}
	th.enqueue(&binderWork{cmd: brClearDeathDone, cookie: cookie})
}

// deathRead notes a BR_DEAD_BINDER that a thread read.
func (pr *binderProc) deathRead(w *binderWork) {
	if w.cmd != brDeadBinder || w.death == nil {
		return
	}
	if pr.delivered == nil {
		pr.delivered = map[uint64]*binderDeath{}
	}
	pr.delivered[w.death.cookie] = w.death
}

// deadBinderDone handles BC_DEAD_BINDER_DONE.
func (pr *binderProc) deadBinderDone(th *binderThread, cookie uint64) {
	dt := pr.delivered[cookie]
	if dt == nil {
		return
	}
	delete(pr.delivered, cookie)
	dt.done = true
	if dt.cleared {
		th.enqueue(&binderWork{cmd: brClearDeathDone, cookie: cookie})
	}
}

// node returns the process's node for ptr, made if it is new.
func (pr *binderProc) node(ptr, cookie uint64, flags uint32) *binderNode {
	n := pr.nodes[ptr]
	if n == nil {
		n = &binderNode{proc: pr, ptr: ptr, cookie: cookie, flags: flags, refs: map[*binderRef]struct{}{}}
		pr.nodes[ptr] = n
	}
	return n
}

// refFor returns the process's ref to n, made if it is new. The manager's
// node is always handle 0.
func (pr *binderProc) refFor(n *binderNode) *binderRef {
	if r := pr.byNode[n]; r != nil {
		return r
	}
	var desc uint32
	if n != pr.dev.mgr {
		desc = 1
		for pr.refs[desc] != nil {
			desc++
		}
	}
	r := &binderRef{proc: pr, node: n, desc: desc}
	pr.refs[desc], pr.byNode[n] = r, r
	n.refs[r] = struct{}{}
	n.nrefs++
	return r
}

func (d *binderDevice) incRef(r *binderRef, strong bool, th *binderThread) {
	if strong {
		if r.strong == 0 {
			r.node.strongRefs++
		}
		r.strong++
	} else {
		r.weak++
	}
	d.update(r.node, th)
}

func (d *binderDevice) decRef(r *binderRef, strong bool, th *binderThread) {
	if strong {
		if r.strong == 0 {
			return
		}
		r.strong--
		if r.strong == 0 {
			r.node.strongRefs--
		}
	} else {
		if r.weak == 0 {
			return
		}
		r.weak--
	}
	if r.strong == 0 && r.weak == 0 {
		pr := r.proc
		if pr.refs[r.desc] == r {
			delete(pr.refs, r.desc)
		}
		delete(pr.byNode, r.node)
		delete(r.node.refs, r)
		r.node.nrefs--
	}
	d.update(r.node, th)
}

// update tells the owner of n whether others hold it now. The returns go
// to th if it belongs to the owner: it is sending n, and must take its
// counts before the transaction completes and it lets go of the object.
func (d *binderDevice) update(n *binderNode, th *binderThread) {
	pr := n.proc
	if pr == nil || pr.dead {
		return
	}
	strong := n.strongRefs > 0 || n.localStrong > 0
	weak := strong || n.nrefs > 0 || n.localWeak > 0
	queue := func(cmd uint32) {
		w := &binderWork{cmd: cmd, ptr: n.ptr, cookie: n.cookie}
		if th != nil && th.proc == pr {
			th.enqueue(w)
		} else {
			pr.enqueue(w)
		}
	}
	if weak && !n.hasWeak {
		n.hasWeak, n.pendingWeak = true, true
		queue(brIncrefs)
	}
	if strong && !n.hasStrong {
		n.hasStrong, n.pendingStrong = true, true
		queue(brAcquire)
	}
	if !strong && n.hasStrong && !n.pendingStrong && n.txnRefs == 0 {
		n.hasStrong = false
		queue(brRelease)
	}
	if !weak && n.hasWeak && !n.pendingWeak && !n.hasStrong && n.txnRefs == 0 {
		n.hasWeak = false
		queue(brDecrefs)
	}
	if !weak && !n.hasWeak && !n.hasStrong && n.txnRefs == 0 && pr.nodes[n.ptr] == n {
		delete(pr.nodes, n.ptr)
	}
}

// refCmd is BC_INCREFS, BC_ACQUIRE, BC_RELEASE and BC_DECREFS. Handle 0
// is the manager, also before the process has a ref to it.
func (pr *binderProc) refCmd(th *binderThread, cmd, desc uint32) {
	d := pr.dev
	r := pr.refs[desc]
	if r == nil && desc == 0 && d.mgr != nil && (cmd == bcIncrefs || cmd == bcAcquire) {
		r = pr.refFor(d.mgr)
	}
	if r == nil {
		return
	}
	switch cmd {
	case bcIncrefs:
		d.incRef(r, false, th)
	case bcAcquire:
		d.incRef(r, true, th)
	case bcRelease:
		d.decRef(r, true, th)
	case bcDecrefs:
		d.decRef(r, false, th)
	}
}

// alloc finds room for size bytes in the receive buffer.
func (pr *binderProc) alloc(size uint64) *binderBuffer {
	if pr.buf == nil {
		return nil
	}
	size = max(align8(size), 8)
	off := uint64(0)
	i := 0
	for ; i < len(pr.bufs); i++ {
		if pr.bufs[i].off-off >= size {
			break
		}
		off = pr.bufs[i].off + pr.bufs[i].size
	}
	if off+size > pr.bufSize {
		return nil
	}
	b := &binderBuffer{off: off, size: size}
	pr.bufs = append(pr.bufs, nil)
	copy(pr.bufs[i+1:], pr.bufs[i:])
	pr.bufs[i] = b
	return b
}

func (pr *binderProc) dropBuffer(b *binderBuffer) {
	for i, x := range pr.bufs {
		if x == b {
			pr.bufs = append(pr.bufs[:i], pr.bufs[i+1:]...)
			return
		}
	}
}

// release lets go of the counts that a buffer holds.
func (d *binderDevice) release(b *binderBuffer, th *binderThread) {
	for _, h := range b.holds {
		if h.ref != nil {
			d.decRef(h.ref, h.strong, th)
			continue
		}
		if h.txn {
			h.node.txnRefs--
			d.update(h.node, th)
			continue
		}
		if h.strong {
			h.node.localStrong--
		} else {
			h.node.localWeak--
		}
		d.update(h.node, th)
	}
	b.holds = nil
}

// freeBuffer is BC_FREE_BUFFER. A one-way transaction lets the next one to
// its node go.
func (pr *binderProc) freeBuffer(th *binderThread, va uint64) {
	base := pr.va()
	var b *binderBuffer
	for _, x := range pr.bufs {
		if base+x.off == va {
			b = x
			break
		}
	}
	if b == nil || !b.delivered {
		return
	}
	pr.dropBuffer(b)
	pr.dev.release(b, th)
	if n := b.node; b.async && n != nil {
		if len(n.asyncTodo) > 0 && !pr.dead {
			w := n.asyncTodo[0]
			n.asyncTodo = n.asyncTodo[1:]
			pr.enqueue(w)
		} else {
			n.asyncBusy = false
		}
	}
}

// secContext is the security context of a sender, for a manager that asks
// for it. There is no SELinux: every process has that of su, which may do
// anything on userdebug builds.
func binderSecContext(*Thread) string { return "u:r:su:s0" }

// transact is BC_TRANSACTION and BC_REPLY (and their _SG forms). It
// returns the files to drop and whether the sender must read an error now.
func (pr *binderProc) transact(t *Thread, th *binderThread, td []byte, sgSize uint64, reply bool) ([]*File, bool) {
	d := pr.dev
	var inReply *binderTxn
	fail := func(cmd uint32, files []*File) ([]*File, bool) {
		if binderDebug || segvTrace {
			_, _, line, _ := runtime.Caller(1)
			fmt.Fprintf(os.Stderr, "bacon: binder %d/%d transaction failed %#x at binder.go:%d (reply %v)\n", pr.pid, t.TID, cmd, line, reply)
		}
		th.enqueue(&binderWork{cmd: cmd})
		// The caller of a reply that failed learns it too.
		if inReply != nil && cmd == brFailedReply {
			if from := inReply.from; from != nil && !from.proc.dead {
				from.stack = inReply.fromParent
				from.enqueue(&binderWork{cmd: brFailedReply})
			}
		}
		return files, true
	}
	txn := &binderTxn{
		code: ble.Uint32(td[16:]), flags: ble.Uint32(td[20:]),
		pid: uint32(t.P.PID), euid: t.P.Creds.EUID, reply: reply,
	}
	var target *binderProc
	if reply {
		if x := th.stack; x == nil || x.toThread != th {
			return fail(brFailedReply, nil)
		}
		inReply = th.stack
		th.stack = inReply.toParent
		from := inReply.from
		if from == nil || from.proc.dead {
			return fail(brDeadReply, nil)
		}
		target = from.proc
		txn.flags &^= tfOneWay
	} else {
		var n *binderNode
		if h := ble.Uint32(td[0:]); h == 0 {
			n = d.mgr
		} else if r := pr.refs[h]; r != nil {
			n = r.node
		}
		if n == nil || n.proc == nil || n.proc.dead {
			if binderDebug || segvTrace {
				fmt.Fprintf(os.Stderr, "bacon: binder %d/%d to handle %d code %d: %v\n", pr.pid, t.TID, ble.Uint32(td[0:]), ble.Uint32(td[16:]), n != nil)
			}
			return fail(brDeadReply, nil)
		}
		txn.node, target = n, n.proc
	}
	txn.to = target

	dataSize, offSize := ble.Uint64(td[32:]), ble.Uint64(td[40:])
	dataPtr, offPtr := ble.Uint64(td[48:]), ble.Uint64(td[56:])
	if offSize%8 != 0 || dataSize > binderMaxBuf || offSize > binderMaxBuf || sgSize > binderMaxBuf {
		return fail(brFailedReply, nil)
	}
	sec := ""
	if !reply && txn.node.flags&flatTxnSecurityCtx != 0 {
		sec = binderSecContext(t) + "\x00"
	}
	offStart := align8(dataSize)
	sgStart := offStart + align8(offSize)
	secStart := sgStart + align8(sgSize)
	b := target.alloc(secStart + uint64(len(sec)))
	if b == nil {
		return fail(brFailedReply, nil)
	}
	b.dataSize, b.offsetSize = dataSize, offSize
	txn.buf = b
	if !reply {
		txn.node.txnRefs++
		b.holds = append(b.holds, binderHold{node: txn.node, txn: true})
	}
	data := make([]byte, b.size)
	as := t.P.MM
	if as.CopyIn(dataPtr, data[:dataSize]) != nil || as.CopyIn(offPtr, data[offStart:offStart+offSize]) != nil {
		target.dropBuffer(b)
		return fail(brFailedReply, nil)
	}
	base := target.va() + b.off
	if binderDebug && !reply {
		// The interface the call is to: the token after strict mode, work
		// source and header, in UTF-16.
		var tok []byte
		if dataSize >= 16 {
			n := uint64(ble.Uint32(data[12:]))
			for i := uint64(0); i < n && 16+2*i+1 < dataSize; i++ {
				tok = append(tok, data[16+2*i])
			}
		}
		binderTrace(pr, t.TID, "TX", txn.code, target.pid, string(tok))
	}

	// Translate the objects.
	var files []*File
	bad := func() ([]*File, bool) {
		if binderDebug || segvTrace {
			_, _, line, _ := runtime.Caller(1)
			fmt.Fprintf(os.Stderr, "bacon: binder %d/%d bad object at binder.go:%d\n", pr.pid, t.TID, line)
		}
		d.release(b, th)
		target.dropBuffer(b)
		for _, x := range txn.fds {
			files = append(files, x.f)
		}
		return fail(brFailedReply, files)
	}
	type copied struct{ at, n uint64 } // where a buffer object's memory went
	ptrs := map[uint64]copied{}
	sgAt := sgStart
	end := uint64(0)
	for i := uint64(0); i < offSize/8; i++ {
		off := ble.Uint64(data[offStart+8*i:])
		if off%4 != 0 || off < end || off+8 > dataSize {
			return bad()
		}
		o := data[off:]
		typ := ble.Uint32(o)
		var size uint64
		switch typ {
		case binderTypeBinder, binderTypeWeakBinder, binderTypeHandle, binderTypeWeakHandle, binderTypeFD:
			size = 24
		case binderTypeFDA:
			size = 32
		case binderTypePtr:
			size = 40
		default:
			return bad()
		}
		if off+size > dataSize {
			return bad()
		}
		end = off + size
		switch typ {
		case binderTypeBinder, binderTypeWeakBinder:
			strong := typ == binderTypeBinder
			n := pr.node(ble.Uint64(o[8:]), ble.Uint64(o[16:]), ble.Uint32(o[4:]))
			if n.cookie != ble.Uint64(o[16:]) {
				return bad()
			}
			r := target.refFor(n)
			d.incRef(r, strong, th)
			b.holds = append(b.holds, binderHold{ref: r, strong: strong})
			if strong {
				ble.PutUint32(o, binderTypeHandle)
			} else {
				ble.PutUint32(o, binderTypeWeakHandle)
			}
			ble.PutUint64(o[8:], uint64(r.desc))
			ble.PutUint64(o[16:], 0)
		case binderTypeHandle, binderTypeWeakHandle:
			strong := typ == binderTypeHandle
			r := pr.refs[ble.Uint32(o[8:])]
			if r == nil {
				return bad()
			}
			n := r.node
			if n.proc == target {
				if strong {
					n.localStrong++
					ble.PutUint32(o, binderTypeBinder)
				} else {
					n.localWeak++
					ble.PutUint32(o, binderTypeWeakBinder)
				}
				d.update(n, th)
				b.holds = append(b.holds, binderHold{node: n, strong: strong})
				ble.PutUint64(o[8:], n.ptr)
				ble.PutUint64(o[16:], n.cookie)
			} else {
				tr := target.refFor(n)
				d.incRef(tr, strong, th)
				b.holds = append(b.holds, binderHold{ref: tr, strong: strong})
				ble.PutUint64(o[8:], uint64(tr.desc))
				ble.PutUint64(o[16:], 0)
			}
		case binderTypeFD:
			f, err := t.FDs().Get(int(ble.Uint32(o[8:])))
			if err != nil {
				return bad()
			}
			txn.fds = append(txn.fds, binderFD{off + 8, f})
		case binderTypePtr:
			src, n := ble.Uint64(o[8:]), ble.Uint64(o[16:])
			if sgAt+align8(n) > sgStart+sgSize || as.CopyIn(src, data[sgAt:sgAt+n]) != nil {
				return bad()
			}
			ble.PutUint64(o[8:], base+sgAt)
			if ble.Uint32(o[4:])&bufferFlagHasParent != 0 {
				p, ok := ptrs[ble.Uint64(o[24:])]
				at := ble.Uint64(o[32:])
				if !ok || at+8 > p.n {
					return bad()
				}
				ble.PutUint64(data[p.at+at:], base+sgAt)
			}
			ptrs[i] = copied{sgAt, n}
			sgAt += align8(n)
		case binderTypeFDA:
			num, at := ble.Uint64(o[8:]), ble.Uint64(o[24:])
			p, ok := ptrs[ble.Uint64(o[16:])]
			if !ok || at+4*num > p.n {
				return bad()
			}
			for j := uint64(0); j < num; j++ {
				where := p.at + at + 4*j
				f, err := t.FDs().Get(int(ble.Uint32(data[where:])))
				if err != nil {
					return bad()
				}
				txn.fds = append(txn.fds, binderFD{where, f})
			}
		}
	}
	if sec != "" {
		copy(data[secStart:], sec)
		txn.secctx = base + secStart
	}
	if target.buf.WriteAt(data, b.off) != nil {
		return bad()
	}

	switch {
	case reply:
		from := inReply.from
		from.stack = inReply.fromParent
		from.enqueue(&binderWork{txn: txn})
	case txn.flags&tfOneWay != 0:
		b.async, b.node = true, txn.node
		if txn.node.asyncBusy {
			txn.node.asyncTodo = append(txn.node.asyncTodo, &binderWork{txn: txn})
		} else {
			txn.node.asyncBusy = true
			target.enqueue(&binderWork{txn: txn})
		}
	default:
		txn.from = th
		txn.fromParent = th.stack
		th.stack = txn
		// A thread of the target that waits for this thread's reply to it
		// takes the call: the call may be what that reply needs.
		var to *binderThread
		for x := txn.fromParent; x != nil; x = x.fromParent {
			if x.from != nil && x.from.proc == target {
				to = x.from
				break
			}
		}
		if to != nil {
			to.enqueue(&binderWork{txn: txn})
		} else {
			target.enqueue(&binderWork{txn: txn})
		}
	}
	th.enqueue(&binderWork{cmd: brTransactionComplete})
	return nil, false
}

// read writes returns to [buf+*done, buf+size), waiting for one if there is
// none.
func (pr *binderProc) read(t *Thread, f *File, buf, size uint64, done *uint64) error {
	d := pr.dev
	var out []byte
	fresh := *done == 0
	if fresh {
		out = ble.AppendUint32(out, brNoop)
	}
	put := func(cmd uint32, args ...uint64) {
		out = ble.AppendUint32(out, cmd)
		for _, a := range args {
			out = ble.AppendUint64(out, a)
		}
	}
	d.mu.Lock()
	th := pr.thread(t)
	// Whether the thread takes the process's work is decided before it reads,
	// as Linux decides it: a thread with its own work (the completion of a
	// one-way call it made) reads only that, and a call to the process waits
	// for another read. libbinder leaves what follows the completion unread,
	// and would run the call inside the next call it makes.
	forProc := th.stack == nil && len(th.todo) == 0 && th.looper&(looperRegistered|looperEntered) != 0
loop:
	for {
		var w *binderWork
		mine := len(th.todo) > 0
		switch {
		case mine:
			w = th.todo[0]
		case forProc && len(pr.todo) > 0:
			w = pr.todo[0]
		}
		if w == nil {
			if len(out) > 4 || !fresh && len(out) > 0 || th.needReturn {
				break loop
			}
			if f.NonBlock() {
				d.mu.Unlock()
				return EAGAIN
			}
			if forProc {
				pr.waiting = append(pr.waiting, th)
			}
			d.mu.Unlock()
			err := t.Block(th.wake, -1)
			d.mu.Lock()
			for i, x := range pr.waiting {
				if x == th {
					pr.waiting = append(pr.waiting[:i], pr.waiting[i+1:]...)
					break
				}
			}
			if err == EINTR {
				d.mu.Unlock()
				return ERESTARTSYS
			}
			if len(out) <= 4 {
				forProc = th.stack == nil && len(th.todo) == 0 && th.looper&(looperRegistered|looperEntered) != 0
			}
			continue
		}
		need := uint64(4)
		switch {
		case w.txn != nil:
			need += btdSize + 8
		case w.cmd == brIncrefs || w.cmd == brAcquire || w.cmd == brRelease || w.cmd == brDecrefs:
			need += 16
		case w.cmd == brDeadBinder || w.cmd == brClearDeathDone:
			need += 8
		}
		if *done+uint64(len(out))+need > size {
			break // no room: it is read next time
		}
		if mine {
			th.todo = th.todo[1:]
		} else {
			pr.todo = pr.todo[1:]
		}
		if w.txn != nil {
			out = pr.deliver(t, th, w.txn, out)
			break // one transaction at a time
		}
		switch w.cmd {
		case brIncrefs, brAcquire, brRelease, brDecrefs:
			put(w.cmd, w.ptr, w.cookie)
		case brDeadBinder, brClearDeathDone:
			put(w.cmd, w.cookie)
			pr.deathRead(w)
		default:
			put(w.cmd)
		}
		if w.cmd == brDeadBinder {
			// One at a time, as Linux: its recipient may make a call, and
			// libbinder would run a notification left in its buffer inside
			// that call, with the locks of the first held (system_server's
			// window and activity managers deadlocked so).
			break
		}
	}
	// Ask for another looper when none is left to wait for work.
	if fresh && pr.requested == 0 && len(pr.waiting) == 0 && pr.started < pr.maxThreads &&
		th.looper&(looperRegistered|looperEntered) != 0 && !pr.dead {
		pr.requested++
		ble.PutUint32(out, brSpawnLooper)
	}
	d.mu.Unlock()
	if binderDebug {
		for i := 0; i+4 <= len(out); {
			c := ble.Uint32(out[i:])
			n := 4 + int(c>>16&0x3fff)
			binderTrace(pr, t.TID, "BR", c, out[i+4:min(i+n, len(out))])
			i += n
		}
	}
	if t.P.MM.CopyOut(buf+*done, out) != nil {
		return EFAULT
	}
	*done += uint64(len(out))
	return nil
}

// deliver gives th a transaction or a reply: its files are installed and
// their numbers written to the buffer, and a call goes on the thread's
// stack until it replies.
func (pr *binderProc) deliver(t *Thread, th *binderThread, txn *binderTxn, out []byte) []byte {
	b := txn.buf
	for _, x := range txn.fds {
		fd, err := t.FDs().Install(x.f, 0, true, t.P.fdLimit())
		if err != nil {
			fd = -1
		}
		var v [4]byte
		ble.PutUint32(v[:], uint32(int32(fd)))
		pr.buf.WriteAt(v[:], b.off+x.off)
	}
	txn.fds = nil
	b.delivered = true
	base := pr.va() + b.off
	var td [btdSize]byte
	cmd := uint32(brReply)
	if !txn.reply {
		cmd = brTransaction
		ble.PutUint64(td[0:], txn.node.ptr)
		ble.PutUint64(td[8:], txn.node.cookie)
		if txn.flags&tfOneWay == 0 {
			txn.toThread = th
			txn.toParent = th.stack
			th.stack = txn
		}
	}
	ble.PutUint32(td[16:], txn.code)
	ble.PutUint32(td[20:], txn.flags)
	ble.PutUint32(td[24:], txn.pid)
	ble.PutUint32(td[28:], txn.euid)
	ble.PutUint64(td[32:], b.dataSize)
	ble.PutUint64(td[40:], b.offsetSize)
	ble.PutUint64(td[48:], base)
	ble.PutUint64(td[56:], base+align8(b.dataSize))
	if txn.secctx != 0 {
		cmd = brTransactionSecCtx
	}
	out = ble.AppendUint32(out, cmd)
	out = append(out, td[:]...)
	if txn.secctx != 0 {
		out = ble.AppendUint64(out, txn.secctx)
	}
	return out
}

// deadReply fails a call whose target has gone: its sender reads
// BR_DEAD_REPLY.
func deadReply(txn *binderTxn) {
	if from := txn.from; from != nil && !from.proc.dead {
		from.stack = txn.fromParent
		from.enqueue(&binderWork{cmd: brDeadReply})
	}
}

// threadGone fails the calls that th was handling.
func (pr *binderProc) threadGone(th *binderThread) {
	for x := th.stack; x != nil; {
		if x.toThread == th {
			next := x.toParent
			deadReply(x)
			x = next
		} else {
			x = x.fromParent
		}
	}
	th.stack = nil
	for i, x := range pr.waiting {
		if x == th {
			pr.waiting = append(pr.waiting[:i], pr.waiting[i+1:]...)
			break
		}
	}
}

// Flush is a close of one of the process's descriptors of binder, as
// Linux's binder_flush: each of its threads returns from the read it waits
// in, without work. libbinder's IPCThreadState::stopProcess closes the
// descriptor so that the thread pool ends (its threads find no descriptor
// on their next read): app_process's tools (uiautomator, am instrument)
// end so, else ART's DestroyJavaVM waits for those non-daemon threads.
func (pr *binderProc) Flush() {
	d := pr.dev
	d.mu.Lock()
	for _, th := range pr.threads {
		th.needReturn = true
		th.signal()
	}
	d.mu.Unlock()
}

// Release ends the process: its nodes die, with notifications to those who
// asked, calls to it and those it was handling fail, its refs go.
func (pr *binderProc) Release() {
	d := pr.dev
	var files []*File
	d.mu.Lock()
	pr.dead = true
	drop := func(w *binderWork) {
		if w.txn == nil {
			return
		}
		for _, x := range w.txn.fds {
			files = append(files, x.f)
		}
		if !w.txn.reply {
			deadReply(w.txn)
		}
	}
	for _, w := range pr.todo {
		drop(w)
	}
	pr.todo = nil
	for _, th := range pr.threads {
		for _, w := range th.todo {
			drop(w)
		}
		th.todo = nil
		pr.threadGone(th)
	}
	for _, n := range pr.nodes {
		for _, w := range n.asyncTodo {
			drop(w)
		}
		n.asyncTodo = nil
		n.proc = nil
		for r := range n.refs {
			if r.death != nil && !r.death.sent && !r.proc.dead {
				r.death.sent = true
				r.proc.enqueue(&binderWork{cmd: brDeadBinder, cookie: r.death.cookie, death: r.death})
			}
		}
	}
	if d.mgr != nil && d.mgr.proc == nil {
		d.mgr = nil
	}
	for _, r := range pr.refs {
		n := r.node
		delete(n.refs, r)
		n.nrefs--
		if r.strong > 0 {
			n.strongRefs--
		}
		d.update(n, nil)
	}
	pr.refs, pr.byNode, pr.nodes, pr.bufs = nil, nil, nil, nil
	if pr.buf != nil {
		pr.buf.Release()
	}
	d.mu.Unlock()
	for _, f := range files {
		f.DecRef()
	}
}
