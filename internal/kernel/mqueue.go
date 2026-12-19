package kernel

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// ---- POSIX message queues ----
//
// The C libraries strip the leading slash of a name; the queues of a
// container are in IPC state, by name, and appear in /dev/mqueue as files
// that tell their state. A descriptor is pollable: readable while there is
// a message, writable while there is room.

const (
	mqPrioMax     = 32768 // MQ_PRIO_MAX
	mqDefMaxMsg   = 10    // /proc/sys/fs/mqueue/msg_default
	mqDefMsgSize  = 8192  // msgsize_default
	mqMaxMsg      = 10    // msg_max: more needs CAP_SYS_RESOURCE
	mqMaxMsgSize  = 8192  // msgsize_max
	mqHardMaxMsg  = 65536 // HARD_MSGMAX
	mqHardMsgSize = 16 << 20
	mqQueuesMax   = 256 // queues_max
	mqAttrSize    = 64  // struct mq_attr

	SI_MESGQ = -3
)

type mqMsg struct {
	prio uint32
	data []byte
}

type mqueue struct {
	mu              sync.Mutex
	name            string // "" once unlinked
	mode, uid, gid  uint32
	maxmsg, msgsize int
	msgs            []mqMsg // highest priority first, oldest first within one
	bytes           int
	q               WaitQueue
	receivers       int // blocked in mq_timedreceive

	// mq_notify
	notifyP     *Process
	notifySig   int
	notifyValue uint64
	notifyHow   int
	notifySock  *File  // SIGEV_THREAD: the netlink socket of the C library's thread; a reference
	notifyKey   []byte // and the cookie that it gets, notifyCookieLen bytes
}

// mq_notify with SIGEV_THREAD: musl and glibc open a netlink socket, have
// a thread of theirs block in recv on it, and pass its descriptor as
// sigev_signo and a cookie of 32 bytes as sigev_value. When a message comes
// (or the registration is removed), the kernel sends the cookie on the
// socket with its last byte set to NOTIFY_WOKENUP (NOTIFY_REMOVED); the
// thread then calls the function (or cleans up).
const (
	notifyCookieLen = 32
	notifyWokenUp   = 1
	notifyRemoved   = 2
)

// clearNotifyLocked ends the registration. It returns what to send to a
// SIGEV_THREAD socket, which the caller does with q.mu released. Called
// with q.mu held.
func (q *mqueue) clearNotifyLocked(how byte) (sock *File, cookie []byte) {
	sock, cookie = q.notifySock, q.notifyKey
	if cookie != nil {
		cookie = append([]byte(nil), cookie...)
		cookie[notifyCookieLen-1] = how
	}
	q.notifyP, q.notifySig, q.notifyHow, q.notifyValue, q.notifySock, q.notifyKey = nil, 0, 0, 0, nil, nil
	return sock, cookie
}

// sendCookie queues cookie on the netlink socket sock and drops the
// reference to it. Nothing happens for a nil sock.
func sendCookie(sock *File, cookie []byte) {
	if sock == nil {
		return
	}
	if nl, ok := sock.Ops.(*netlinkSock); ok {
		nl.mu.Lock()
		nl.resp = append(nl.resp, cookie)
		nl.mu.Unlock()
		nl.q.Notify()
	}
	sock.DecRef()
}

// mqFile is an open queue.
type mqFile struct {
	fileBase
	mq *mqueue
}

func (f *mqFile) Queue() *WaitQueue { return &f.mq.q }

func (f *mqFile) Readiness(mask uint32) uint32 {
	q := f.mq
	q.mu.Lock()
	defer q.mu.Unlock()
	var r uint32
	if len(q.msgs) > 0 {
		r |= POLLIN | POLLRDNORM
	}
	if len(q.msgs) < q.maxmsg {
		r |= POLLOUT | POLLWRNORM
	}
	return r & mask
}

func (f *mqFile) Stat(*File) (Stat, error) {
	q := f.mq
	q.mu.Lock()
	defer q.mu.Unlock()
	return Stat{Mode: S_IFREG | q.mode, Nlink: 1, UID: q.uid, GID: q.gid, Blksize: 4096, Size: int64(len(q.status()))}, nil
}

// Read returns the queue's state, as on Linux.
func (f *mqFile) Read(t *Thread, file *File, p []byte) (int, error) {
	f.mq.mu.Lock()
	s := f.mq.status()
	f.mq.mu.Unlock()
	file.mu.Lock()
	defer file.mu.Unlock()
	if file.Off >= int64(len(s)) {
		return 0, nil
	}
	n := copy(p, s[file.Off:])
	file.Off += int64(n)
	return n, nil
}

// status is the text of the queue's file. Called with q.mu held.
func (q *mqueue) status() string {
	pid := 0
	if q.notifyP != nil {
		pid = q.notifyP.PID
	}
	return fmt.Sprintf("QSIZE:%-10d NOTIFY:%-5d SIGNO:%-5d NOTIFY_PID:%-6d\n", q.bytes, q.notifyHow, q.notifySig, pid)
}

func (st *ipcState) mqueues() map[string]*mqueue {
	if st.mq == nil {
		st.mq = map[string]*mqueue{}
	}
	return st.mq
}

func (t *Thread) mqName(addr uint64) (string, error) {
	name, err := t.str(addr)
	if err != nil {
		return "", err
	}
	switch {
	case len(name) > 255:
		return "", ENAMETOOLONG
	case name == "":
		return "", ENOENT
	case strings.Contains(name, "/"), name == ".", name == "..":
		return "", EACCES
	}
	return name, nil
}

func (t *Thread) sysMqOpen(nameAddr uint64, oflag int, mode uint32, attr uint64) uint64 {
	name, err := t.mqName(nameAddr)
	if err != nil {
		return errno(err)
	}
	acc := oflag & O_ACCMODE
	if acc == O_ACCMODE {
		return errno(EINVAL)
	}
	maxmsg, msgsize := mqDefMaxMsg, mqDefMsgSize
	if oflag&O_CREAT != 0 && attr != 0 {
		b := make([]byte, mqAttrSize)
		if err := t.P.MM.CopyIn(attr, b); err != nil {
			return errno(EFAULT)
		}
		maxmsg, msgsize = int(int64(binary.LittleEndian.Uint64(b[8:]))), int(int64(binary.LittleEndian.Uint64(b[16:])))
	}
	// The attributes matter only for a new queue.
	badAttr := maxmsg <= 0 || msgsize <= 0 || maxmsg > mqHardMaxMsg || msgsize > mqHardMsgSize ||
		!t.capable(capSysResource) && (maxmsg > mqMaxMsg || msgsize > mqMaxMsgSize)
	st := t.P.k.ipc()
	st.mu.Lock()
	qs := st.mqueues()
	q := qs[name]
	switch {
	case q != nil && oflag&O_CREAT != 0 && oflag&O_EXCL != 0:
		st.mu.Unlock()
		return errno(EEXIST)
	case q == nil && oflag&O_CREAT == 0:
		st.mu.Unlock()
		return errno(ENOENT)
	case q == nil:
		if badAttr {
			st.mu.Unlock()
			return errno(EINVAL)
		}
		if len(qs) >= mqQueuesMax && !t.capable(capSysResource) {
			st.mu.Unlock()
			return errno(ENOSPC)
		}
		uid, gid := t.creds()
		q = &mqueue{name: name, mode: mode & 0o777 &^ t.P.FS.Umask, uid: uid, gid: gid, maxmsg: maxmsg, msgsize: msgsize}
		qs[name] = q
	default:
		want := uint32(0)
		if acc != O_WRONLY {
			want |= ipcPermRead
		}
		if acc != O_RDONLY {
			want |= ipcPermWrite
		}
		q.mu.Lock()
		ok := t.ipcAllowed(q.uid, q.gid, q.uid, q.gid, q.mode, want)
		q.mu.Unlock()
		if !ok {
			st.mu.Unlock()
			return errno(EACCES)
		}
	}
	st.mu.Unlock()
	f := NewFile(&mqFile{mq: q}, nil, acc|oflag&O_NONBLOCK, "/"+name)
	return t.newFD(f, oflag&O_CLOEXEC != 0)
}

func (t *Thread) sysMqUnlink(nameAddr uint64) uint64 {
	name, err := t.mqName(nameAddr)
	if err != nil {
		return errno(err)
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	q := st.mqueues()[name]
	if q == nil {
		return errno(ENOENT)
	}
	// /dev/mqueue is sticky.
	if uid, _ := t.creds(); uid != q.uid && !t.capable(capFOwner) {
		return errno(EACCES)
	}
	delete(st.mq, name)
	q.mu.Lock()
	q.name = ""
	q.mu.Unlock()
	return 0
}

// mqFD returns the queue of a descriptor.
func (t *Thread) mqFD(fd int) (*mqueue, *File, error) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, nil, err
	}
	m, ok := f.Ops.(*mqFile)
	if !ok {
		f.DecRef()
		return nil, nil, EBADF
	}
	return m.mq, f, nil
}

// mqWait waits for the queue until the absolute CLOCK_REALTIME time ts (0:
// forever). As on Linux, a bad time matters only if the call waits.
func (t *Thread) mqWait(ch <-chan struct{}, ts uint64) error {
	d := time.Duration(-1)
	if ts != 0 {
		abs, err := t.readTimeout(ts)
		if err != nil {
			return err
		}
		if d = abs - t.P.k.realNow(); d <= 0 {
			return ETIMEDOUT
		}
	}
	switch err := t.Block(ch, d); err {
	case nil, ETIMEDOUT:
		return err
	}
	return EINTR // never restarted after a signal handler (signal(7))
}

func (t *Thread) sysMqTimedsend(fd int, ptr, length uint64, prio uint32, ts uint64) uint64 {
	q, f, err := t.mqFD(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if f.Flags()&O_ACCMODE == O_RDONLY {
		return errno(EBADF)
	}
	if prio >= mqPrioMax {
		return errno(EINVAL)
	}
	q.mu.Lock()
	size := q.msgsize
	q.mu.Unlock()
	if length > uint64(size) {
		return errno(EMSGSIZE)
	}
	data := make([]byte, length)
	if err := t.P.MM.CopyIn(ptr, data); err != nil {
		return errno(EFAULT)
	}
	ch := make(chan struct{}, 1)
	q.q.Subscribe(ch)
	defer q.q.Unsubscribe(ch)
	for {
		q.mu.Lock()
		if len(q.msgs) < q.maxmsg {
			i := sort.Search(len(q.msgs), func(i int) bool { return q.msgs[i].prio < prio })
			q.msgs = append(q.msgs, mqMsg{})
			copy(q.msgs[i+1:], q.msgs[i:])
			q.msgs[i] = mqMsg{prio: prio, data: data}
			q.bytes += len(data)
			var p *Process
			var si SigInfo
			var sock *File
			var cookie []byte
			// A notification is for a queue that becomes non-empty while
			// nobody waits to receive.
			if len(q.msgs) == 1 && q.receivers == 0 && q.notifyP != nil {
				p = q.notifyP
				if q.notifyHow == SIGEV_SIGNAL {
					uid, _ := t.creds()
					si = SigInfo{Signo: q.notifySig, Code: SI_MESGQ, PID: int32(t.P.PID), UID: uid, Value: q.notifyValue}
				}
				sock, cookie = q.clearNotifyLocked(notifyWokenUp)
			}
			q.mu.Unlock()
			q.q.Notify()
			if p != nil && si.Signo != 0 {
				p.signal(si)
			}
			sendCookie(sock, cookie)
			return 0
		}
		q.mu.Unlock()
		if f.NonBlock() {
			return errno(EAGAIN)
		}
		if err := t.mqWait(ch, ts); err != nil {
			return errno(err)
		}
	}
}

func (t *Thread) sysMqTimedreceive(fd int, ptr, length, prioPtr, ts uint64) uint64 {
	q, f, err := t.mqFD(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if f.Flags()&O_ACCMODE == O_WRONLY {
		return errno(EBADF)
	}
	q.mu.Lock()
	size := q.msgsize
	q.mu.Unlock()
	if length < uint64(size) {
		return errno(EMSGSIZE)
	}
	ch := make(chan struct{}, 1)
	q.q.Subscribe(ch)
	defer q.q.Unsubscribe(ch)
	for {
		q.mu.Lock()
		if len(q.msgs) > 0 {
			m := q.msgs[0]
			q.msgs = q.msgs[1:]
			q.bytes -= len(m.data)
			q.mu.Unlock()
			q.q.Notify()
			if err := t.P.MM.CopyOut(ptr, m.data); err != nil {
				return errno(EFAULT)
			}
			if prioPtr != 0 {
				var b [4]byte
				binary.LittleEndian.PutUint32(b[:], m.prio)
				if err := t.P.MM.CopyOut(prioPtr, b[:]); err != nil {
					return errno(EFAULT)
				}
			}
			return uint64(len(m.data))
		}
		if f.NonBlock() {
			q.mu.Unlock()
			return errno(EAGAIN)
		}
		q.receivers++
		q.mu.Unlock()
		err := t.mqWait(ch, ts)
		q.mu.Lock()
		q.receivers--
		q.mu.Unlock()
		if err != nil {
			return errno(err)
		}
	}
}

func (t *Thread) sysMqNotify(fd int, sevp uint64) uint64 {
	q, f, err := t.mqFD(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if sevp == 0 {
		q.mu.Lock()
		var sock *File
		var cookie []byte
		if q.notifyP == t.P {
			sock, cookie = q.clearNotifyLocked(notifyRemoved)
		}
		q.mu.Unlock()
		sendCookie(sock, cookie)
		return 0
	}
	var b [64]byte
	if err := t.P.MM.CopyIn(sevp, b[:]); err != nil {
		return errno(EFAULT)
	}
	value := binary.LittleEndian.Uint64(b[0:])
	signo := int(int32(binary.LittleEndian.Uint32(b[8:])))
	how := int(int32(binary.LittleEndian.Uint32(b[12:])))
	var sock *File
	var cookie []byte
	switch how {
	case SIGEV_NONE:
	case SIGEV_SIGNAL:
		if signo <= 0 || signo > 64 {
			return errno(EINVAL)
		}
	case SIGEV_THREAD:
		// The descriptor of the netlink socket, and the cookie.
		cookie = make([]byte, notifyCookieLen)
		if err := t.P.MM.CopyIn(value, cookie); err != nil {
			return errno(EFAULT)
		}
		sf, err := t.getFile(signo)
		if err != nil {
			return errno(EBADF)
		}
		if _, ok := sf.Ops.(*netlinkSock); !ok {
			sf.DecRef()
			if _, isSock := sf.Ops.(*socket); isSock {
				return errno(EINVAL)
			}
			return errno(ENOTSOCK)
		}
		sock = sf // the queue keeps this reference
	default:
		return errno(EINVAL)
	}
	q.mu.Lock()
	var oldSock *File
	var oldCookie []byte
	if q.notifyP != nil && q.notifyP != t.P {
		p := q.notifyP
		p.mu.Lock()
		gone := p.zombie || p.exiting
		p.mu.Unlock()
		if !gone {
			q.mu.Unlock()
			if sock != nil {
				sock.DecRef()
			}
			return errno(EBUSY)
		}
		oldSock, oldCookie = q.clearNotifyLocked(notifyRemoved)
	}
	if q.notifyP == t.P {
		q.mu.Unlock()
		if sock != nil {
			sock.DecRef()
		}
		return errno(EBUSY)
	}
	q.notifyP, q.notifySig, q.notifyHow, q.notifyValue = t.P, signo, how, value
	q.notifySock, q.notifyKey = sock, cookie
	q.mu.Unlock()
	sendCookie(oldSock, oldCookie)
	return 0
}

func (t *Thread) sysMqGetsetattr(fd int, newAttr, oldAttr uint64) uint64 {
	q, f, err := t.mqFD(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	var nb []byte
	if newAttr != 0 {
		nb = make([]byte, mqAttrSize)
		if err := t.P.MM.CopyIn(newAttr, nb); err != nil {
			return errno(EFAULT)
		}
		if binary.LittleEndian.Uint64(nb)&^uint64(O_NONBLOCK) != 0 {
			return errno(EINVAL)
		}
	}
	if oldAttr != 0 {
		b := make([]byte, mqAttrSize)
		if f.NonBlock() {
			binary.LittleEndian.PutUint64(b[0:], O_NONBLOCK)
		}
		q.mu.Lock()
		binary.LittleEndian.PutUint64(b[8:], uint64(q.maxmsg))
		binary.LittleEndian.PutUint64(b[16:], uint64(q.msgsize))
		binary.LittleEndian.PutUint64(b[24:], uint64(len(q.msgs)))
		q.mu.Unlock()
		if err := t.P.MM.CopyOut(oldAttr, b); err != nil {
			return errno(EFAULT)
		}
	}
	if nb != nil {
		fl := f.Flags() &^ O_NONBLOCK
		if binary.LittleEndian.Uint64(nb)&O_NONBLOCK != 0 {
			fl |= O_NONBLOCK
		}
		f.SetFlags(fl)
	}
	return 0
}

// mqueueDir is /dev/mqueue: a file for each queue.
func (k *Kernel) mqueueDir() *vfs.Inode {
	d := dirNode(func() map[string]*vfs.Inode {
		st := k.ipc()
		st.mu.Lock()
		qs := make(map[string]*mqueue, len(st.mq))
		for n, q := range st.mq {
			qs[n] = q
		}
		st.mu.Unlock()
		m := make(map[string]*vfs.Inode, len(qs))
		for name, q := range qs {
			n := genText(func() string {
				q.mu.Lock()
				defer q.mu.Unlock()
				return q.status()
			})
			q.mu.Lock()
			n.Mode, n.UID, n.GID = S_IFREG|q.mode, q.uid, q.gid
			q.mu.Unlock()
			m[name] = n
		}
		return m
	})
	d.Mode = S_IFDIR | 0o1777
	return d
}

func (t *Thread) mqSyscall(nr, a0, a1, a2, a3, a4 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	case SYS_MQ_OPEN:
		return t.sysMqOpen(a0, i(a1), uint32(a2), a3), true
	case SYS_MQ_UNLINK:
		return t.sysMqUnlink(a0), true
	case SYS_MQ_TIMEDSEND:
		return t.sysMqTimedsend(i(a0), a1, a2, uint32(a3), a4), true
	case SYS_MQ_TIMEDRECEIVE:
		return t.sysMqTimedreceive(i(a0), a1, a2, a3, a4), true
	case SYS_MQ_NOTIFY:
		return t.sysMqNotify(i(a0), a1), true
	case SYS_MQ_GETSETATTR:
		return t.sysMqGetsetattr(i(a0), a1, a2), true
	}
	return 0, false
}
