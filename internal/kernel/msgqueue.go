package kernel

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Message queues: those of System V (msgget) and of POSIX (mq_open).

const (
	msgMax = 8192  // the longest message
	msgMnb = 16384 // the bytes a queue holds

	MSG_NOERROR = 0o10000
	MSG_EXCEPT  = 0o20000
	MSG_COPY    = 0o40000

	MSG_STAT = 11
	MSG_INFO = 12
)

type sysvMsg struct {
	Type int64
	Data []byte
}

// msgQueue is a System V message queue, under ipcState.mu.
type msgQueue struct {
	id                  int
	key                 int32
	mode                uint32
	uid, gid            uint32
	cuid, cgid          uint32
	msgs                []sysvMsg
	bytes, limit        int
	lspid, lrpid        int32
	stime, rtime, ctime time.Time
	removed             bool
	q                   WaitQueue
}

// mayIPC reports whether t may use an IPC object: want is 4 to read, 2 to
// write.
func (t *Thread) mayIPC(mode, uid, gid, cuid, cgid, want uint32) bool {
	c := t.P.creds()
	switch {
	case c.EUID == uid || c.EUID == cuid:
		mode >>= 6
	case c.EGID == gid || c.EGID == cgid || slices.Contains(c.Groups, gid) || slices.Contains(c.Groups, cgid):
		mode >>= 3
	}
	return mode&want == want || c.effective.has(capIPCOwner)
}

func (q *msgQueue) allows(t *Thread, want uint32) bool {
	return t.mayIPC(q.mode, q.uid, q.gid, q.cuid, q.cgid, want)
}

func (t *Thread) sysMsgget(key int32, flags int) uint64 {
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	if key != IPC_PRIVATE {
		for _, q := range st.msg {
			if q.key != key {
				continue
			}
			if flags&IPC_CREAT != 0 && flags&IPC_EXCL != 0 {
				return errno(EEXIST)
			}
			if want := uint32(flags) >> 6 & 7; !q.allows(t, want&6) {
				return errno(EACCES)
			}
			return uint64(q.id)
		}
		if flags&IPC_CREAT == 0 {
			return errno(ENOENT)
		}
	}
	c := t.P.creds()
	q := &msgQueue{id: st.nextID, key: key, mode: uint32(flags) & 0o777, limit: msgMnb, ctime: time.Now(),
		uid: c.EUID, gid: c.EGID, cuid: c.EUID, cgid: c.EGID}
	st.nextID++
	if st.msg == nil {
		st.msg = map[int]*msgQueue{}
	}
	st.msg[q.id] = q
	return uint64(q.id)
}

func (t *Thread) sysMsgsnd(id int, ptr, size uint64, flags int) uint64 {
	if size > msgMax {
		return errno(EINVAL)
	}
	b := make([]byte, 8+size)
	if err := t.P.MM.CopyIn(ptr, b); err != nil {
		return errno(EFAULT)
	}
	m := sysvMsg{int64(binary.LittleEndian.Uint64(b)), b[8:]}
	if m.Type < 1 {
		return errno(EINVAL)
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	q := st.msg[id]
	if q == nil {
		return errno(EINVAL)
	}
	if !q.allows(t, 2) {
		return errno(EACCES)
	}
	ch := make(chan struct{}, 1)
	q.q.Subscribe(ch)
	defer q.q.Unsubscribe(ch)
	for {
		if q.removed {
			return errno(EIDRM)
		}
		if q.bytes+len(m.Data) <= q.limit && len(q.msgs) < q.limit {
			break
		}
		if flags&IPC_NOWAIT != 0 {
			return errno(EAGAIN)
		}
		st.mu.Unlock()
		err := t.Block(ch, -1)
		st.mu.Lock()
		if err == EINTR {
			return errno(EINTR)
		}
	}
	q.msgs = append(q.msgs, m)
	q.bytes += len(m.Data)
	q.lspid, q.stime = int32(t.P.PID), time.Now()
	q.q.Notify()
	return 0
}

// find returns the index of the message that msgrcv takes for typ, or -1.
func (q *msgQueue) find(typ int64, flags int) int {
	best := -1
	for i, m := range q.msgs {
		switch {
		case flags&MSG_COPY != 0:
			if int64(i) == typ {
				return i
			}
		case typ == 0, typ > 0 && (m.Type == typ) != (flags&MSG_EXCEPT != 0):
			return i
		case typ < 0 && m.Type <= -typ && (best < 0 || m.Type < q.msgs[best].Type):
			best = i
		}
	}
	return best
}

func (t *Thread) sysMsgrcv(id int, ptr, size uint64, typ int64, flags int) uint64 {
	if int64(size) < 0 {
		return errno(EINVAL)
	}
	if flags&MSG_COPY != 0 && (flags&IPC_NOWAIT == 0 || flags&MSG_EXCEPT != 0) {
		return errno(EINVAL)
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	q := st.msg[id]
	if q == nil {
		return errno(EINVAL)
	}
	if !q.allows(t, 4) {
		return errno(EACCES)
	}
	ch := make(chan struct{}, 1)
	q.q.Subscribe(ch)
	defer q.q.Unsubscribe(ch)
	for {
		if q.removed {
			return errno(EIDRM)
		}
		if i := q.find(typ, flags); i >= 0 {
			m := q.msgs[i]
			if uint64(len(m.Data)) > size && flags&MSG_NOERROR == 0 {
				return errno(E2BIG)
			}
			data := m.Data[:min(uint64(len(m.Data)), size)]
			if flags&MSG_COPY == 0 {
				q.msgs = slices.Delete(q.msgs, i, i+1)
				q.bytes -= len(m.Data)
				q.lrpid, q.rtime = int32(t.P.PID), time.Now()
				q.q.Notify()
			}
			if t.P.MM.CopyOut(ptr, append(binary.LittleEndian.AppendUint64(nil, uint64(m.Type)), data...)) != nil {
				return errno(EFAULT)
			}
			return uint64(len(data))
		}
		if flags&IPC_NOWAIT != 0 {
			return errno(ENOMSG)
		}
		st.mu.Unlock()
		err := t.Block(ch, -1)
		st.mu.Lock()
		if err == EINTR {
			return errno(EINTR)
		}
	}
}

func (t *Thread) sysMsgctl(id, cmd int, buf uint64) uint64 {
	cmd &^= 0x100 // IPC_64
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	le := binary.LittleEndian
	if cmd == IPC_INFO || cmd == MSG_INFO {
		last, msgs, bytes := 0, 0, 0
		for i, q := range st.msg {
			last = max(last, i)
			msgs += len(q.msgs)
			bytes += q.bytes
		}
		pool, hdrs, seg := 512000, 16384, 0xffff
		if cmd == MSG_INFO {
			pool, hdrs = len(st.msg), bytes
		}
		b := make([]byte, 32)
		for i, v := range []int{pool, msgs, msgMax, msgMnb, 32000, 16, hdrs} {
			le.PutUint32(b[4*i:], uint32(v))
		}
		le.PutUint16(b[28:], uint16(seg))
		if t.P.MM.CopyOut(buf, b) != nil {
			return errno(EFAULT)
		}
		return uint64(last)
	}
	q := st.msg[id]
	if q == nil {
		return errno(EINVAL)
	}
	c := t.P.creds()
	owner := c.EUID == q.uid || c.EUID == q.cuid || c.effective.has(capSysAdmin)
	switch cmd {
	case IPC_STAT, MSG_STAT:
		if !q.allows(t, 4) {
			return errno(EACCES)
		}
		b := make([]byte, 120)
		for i, v := range []uint32{uint32(q.key), q.uid, q.gid, q.cuid, q.cgid, q.mode} {
			le.PutUint32(b[4*i:], v)
		}
		for i, v := range []int64{unixOrZero(q.stime), unixOrZero(q.rtime), unixOrZero(q.ctime),
			int64(q.bytes), int64(len(q.msgs)), int64(q.limit)} {
			le.PutUint64(b[48+8*i:], uint64(v))
		}
		le.PutUint32(b[96:], uint32(q.lspid))
		le.PutUint32(b[100:], uint32(q.lrpid))
		if t.P.MM.CopyOut(buf, b) != nil {
			return errno(EFAULT)
		}
		if cmd == MSG_STAT {
			return uint64(id)
		}
		return 0
	case IPC_SET:
		if !owner {
			return errno(EPERM)
		}
		b := make([]byte, 120)
		if t.P.MM.CopyIn(buf, b) != nil {
			return errno(EFAULT)
		}
		limit := le.Uint64(b[88:])
		if limit > msgMnb && !c.effective.has(capSysResource) {
			return errno(EPERM)
		}
		q.uid, q.gid, q.mode = le.Uint32(b[4:]), le.Uint32(b[8:]), le.Uint32(b[20:])&0o777
		q.limit, q.ctime = int(min(limit, 1<<30)), time.Now()
		q.q.Notify()
		return 0
	case IPC_RMID:
		if !owner {
			return errno(EPERM)
		}
		q.removed = true
		delete(st.msg, id)
		q.q.Notify()
		return 0
	}
	return errno(EINVAL)
}

// ---- POSIX ----

const (
	mqDefMsgs, mqDefSize = 10, 8192
	mqMaxMsgs, mqMaxSize = 65536, 16 << 20

	SI_MESGQ = -3
)

type posixMsg struct {
	Prio uint32
	Data []byte
}

// posixMQ is a message queue of mq_open.
type posixMQ struct {
	mu       sync.Mutex
	name     string
	mode     uint32
	uid, gid uint32
	maxMsgs  int
	msgSize  int
	msgs     []posixMsg // the next one first
	waiting  int        // threads in mq_receive
	q        WaitQueue

	// mq_notify.
	notify   *Process
	how      int // SIGEV_*
	signo    int
	value    uint64
	netlink  *File // of SIGEV_THREAD, which glibc waits on
	netlinkC []byte
}

// mqFile is a descriptor of one.
type mqFile struct {
	fileBase
	mq *posixMQ
}

func (f *mqFile) Queue() *WaitQueue { return &f.mq.q }

func (f *mqFile) Readiness(mask uint32) uint32 {
	f.mq.mu.Lock()
	defer f.mq.mu.Unlock()
	var r uint32
	if len(f.mq.msgs) > 0 {
		r |= POLLIN | POLLRDNORM
	}
	if len(f.mq.msgs) < f.mq.maxMsgs {
		r |= POLLOUT | POLLWRNORM
	}
	return r & mask
}

func (f *mqFile) Stat(*File) (Stat, error) {
	q := f.mq
	q.mu.Lock()
	defer q.mu.Unlock()
	return Stat{Dev: 0x13, Mode: S_IFREG | q.mode, UID: q.uid, GID: q.gid, Nlink: 1, Size: 80, Blksize: 4096}, nil
}

func (t *Thread) mqName(addr uint64) (string, error) {
	s, err := t.P.MM.CopyInString(addr, 4096)
	if err != nil {
		return "", EFAULT
	}
	switch {
	case s == "":
		return "", ENOENT
	case strings.Contains(s, "/"), s == ".", s == "..":
		return "", EACCES
	case len(s) > 255:
		return "", ENAMETOOLONG
	}
	return s, nil
}

func (t *Thread) sysMqOpen(nameAddr uint64, flags int, mode uint32, attr uint64) uint64 {
	name, err := t.mqName(nameAddr)
	if err != nil {
		return errno(err)
	}
	maxMsgs, msgSize := int64(mqDefMsgs), int64(mqDefSize)
	var attrs []byte
	if flags&O_CREAT != 0 && attr != 0 {
		attrs = make([]byte, 64)
		if t.P.MM.CopyIn(attr, attrs) != nil {
			return errno(EFAULT)
		}
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	q := st.mq[name]
	c := t.P.creds()
	switch {
	case q == nil && flags&O_CREAT == 0:
		return errno(ENOENT)
	case q == nil:
		// The attributes count only for a queue that is made, as on
		// Linux.
		if attrs != nil {
			maxMsgs, msgSize = int64(binary.LittleEndian.Uint64(attrs[8:])), int64(binary.LittleEndian.Uint64(attrs[16:]))
			if maxMsgs <= 0 || msgSize <= 0 || maxMsgs > mqMaxMsgs || msgSize > mqMaxSize {
				return errno(EINVAL)
			}
		}
		q = &posixMQ{name: name, mode: mode &^ t.P.FS.Umask & 0o777, uid: c.EUID, gid: c.EGID,
			maxMsgs: int(maxMsgs), msgSize: int(msgSize)}
		if st.mq == nil {
			st.mq = map[string]*posixMQ{}
		}
		st.mq[name] = q
	case flags&O_CREAT != 0 && flags&O_EXCL != 0:
		return errno(EEXIST)
	default:
		want := map[int]uint32{O_RDONLY: 4, O_WRONLY: 2, O_RDWR: 6}[flags&O_ACCMODE]
		if !t.mayIPC(q.mode, q.uid, q.gid, q.uid, q.gid, want) {
			return errno(EACCES)
		}
	}
	f := NewFile(&mqFile{mq: q}, nil, flags&(O_ACCMODE|O_NONBLOCK), "/"+name)
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

func (t *Thread) sysMqUnlink(nameAddr uint64) uint64 {
	name, err := t.mqName(nameAddr)
	if err != nil {
		return errno(err)
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	q := st.mq[name]
	if q == nil {
		return errno(ENOENT)
	}
	if c := t.P.creds(); c.EUID != q.uid && !c.effective.has(capFOwner) {
		return errno(EACCES)
	}
	delete(st.mq, name)
	return 0
}

func (t *Thread) mqFile(fd int) (*posixMQ, *File, error) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, nil, err
	}
	q, ok := f.Ops.(*mqFile)
	if !ok {
		f.DecRef()
		return nil, nil, EBADF
	}
	return q.mq, f, nil
}

// mqDeadline reads the absolute CLOCK_REALTIME timeout of mq_timedsend.
func (t *Thread) mqDeadline(addr uint64) (deadline, error) {
	if addr == 0 {
		return deadlineFrom(-1), nil
	}
	d, err := t.readTimeout(addr)
	if err != nil {
		return deadline{}, err
	}
	return deadlineFrom(max(d-t.P.k.realNow(), 0)), nil
}

func (t *Thread) sysMqTimedsend(fd int, ptr, size uint64, prio uint32, timeout uint64) uint64 {
	if prio >= 32768 {
		return errno(EINVAL)
	}
	dl, err := t.mqDeadline(timeout)
	if err != nil {
		return errno(err)
	}
	q, f, err := t.mqFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Writable() {
		return errno(EBADF)
	}
	if size > uint64(q.msgSize) {
		return errno(EMSGSIZE)
	}
	m := posixMsg{prio, make([]byte, size)}
	if t.P.MM.CopyIn(ptr, m.Data) != nil {
		return errno(EFAULT)
	}
	if err := t.mqWait(q, f, dl, func() bool { return len(q.msgs) < q.maxMsgs }); err != nil {
		return errno(err)
	}
	// Behind all of the same priority or a higher one.
	i := len(q.msgs)
	for i > 0 && q.msgs[i-1].Prio < prio {
		i--
	}
	q.msgs = slices.Insert(q.msgs, i, m)
	var tell func()
	if len(q.msgs) == 1 && q.waiting == 0 && q.notify != nil {
		tell = q.notifierLocked(1, t) // NOTIFY_WOKENUP
	}
	q.mu.Unlock()
	if tell != nil {
		tell()
	}
	q.q.Notify()
	return 0
}

func (t *Thread) sysMqTimedreceive(fd int, ptr, size, prio, timeout uint64) uint64 {
	dl, err := t.mqDeadline(timeout)
	if err != nil {
		return errno(err)
	}
	q, f, err := t.mqFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Readable() {
		return errno(EBADF)
	}
	if size < uint64(q.msgSize) {
		return errno(EMSGSIZE)
	}
	q.mu.Lock()
	q.waiting++
	q.mu.Unlock()
	err = t.mqWait(q, f, dl, func() bool { return len(q.msgs) > 0 })
	if err != nil {
		q.mu.Lock()
	}
	q.waiting--
	if err != nil {
		q.mu.Unlock()
		return errno(err)
	}
	m := q.msgs[0]
	q.msgs = slices.Delete(q.msgs, 0, 1)
	q.mu.Unlock()
	q.q.Notify()
	if t.P.MM.CopyOut(ptr, m.Data) != nil {
		return errno(EFAULT)
	}
	if prio != 0 && t.P.MM.CopyOut(prio, binary.LittleEndian.AppendUint32(nil, m.Prio)) != nil {
		return errno(EFAULT)
	}
	return uint64(len(m.Data))
}

// mqWait waits for ready and returns with q.mu held, unless there is an error.
func (t *Thread) mqWait(q *posixMQ, f *File, dl deadline, ready func() bool) error {
	ch := make(chan struct{}, 1)
	q.q.Subscribe(ch)
	defer q.q.Unsubscribe(ch)
	for {
		q.mu.Lock()
		if ready() {
			return nil
		}
		q.mu.Unlock()
		if f.NonBlock() {
			return EAGAIN
		}
		rem := dl.remaining()
		if rem == 0 {
			return ETIMEDOUT
		}
		if err := t.Block(ch, rem); err == EINTR {
			return ERESTARTSYS
		}
	}
}

// notifierLocked takes the registration of mq_notify and returns what tells
// its process. Called with q.mu held.
func (q *posixMQ) notifierLocked(what byte, t *Thread) func() {
	p, how, nl, cookie := q.notify, q.how, q.netlink, q.netlinkC
	si := SigInfo{Signo: q.signo, Code: SI_MESGQ, Value: q.value, PID: int32(t.P.PID), UID: t.P.Creds.UID}
	q.notify, q.netlink, q.netlinkC = nil, nil, nil
	return func() {
		switch {
		case nl != nil:
			if s, ok := nl.Ops.(*netlinkSock); ok {
				cookie[31] = what
				s.mu.Lock()
				s.resp = append(s.resp, cookie)
				s.mu.Unlock()
				s.q.Notify()
			}
			nl.DecRef()
		case how == SIGEV_SIGNAL && what == 1:
			p.signal(si)
		}
	}
}

func (t *Thread) sysMqNotify(fd int, sevp uint64) uint64 {
	q, f, err := t.mqFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if sevp == 0 {
		t.P.forgetMQ(q)
		return 0
	}
	var b [64]byte
	if t.P.MM.CopyIn(sevp, b[:16]) != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	value, signo, how := le.Uint64(b[0:]), int(int32(le.Uint32(b[8:]))), int(int32(le.Uint32(b[12:])))
	var nl *File
	var cookie []byte
	switch how {
	case SIGEV_NONE:
	case SIGEV_SIGNAL:
		if signo < 1 || signo > NSIG {
			return errno(EINVAL)
		}
	case SIGEV_THREAD: // signo is a netlink socket, value points to what to send there
		if nl, err = t.getFile(signo); err != nil {
			return errno(err)
		}
		if _, ok := nl.Ops.(*netlinkSock); !ok {
			_, isSock := nl.Ops.(*socket)
			nl.DecRef()
			if !isSock {
				return errno(ENOTSOCK) // as Linux's netlink_getsockbyfilp
			}
			return errno(EINVAL)
		}
		cookie = make([]byte, 32)
		if t.P.MM.CopyIn(value, cookie) != nil {
			nl.DecRef()
			return errno(EFAULT)
		}
	default:
		return errno(EINVAL)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.notify != nil {
		if nl != nil {
			nl.DecRef()
		}
		return errno(EBUSY)
	}
	q.notify, q.how, q.signo, q.value, q.netlink, q.netlinkC = t.P, how, signo, value, nl, cookie
	return 0
}

// forgetMQ removes the registration of p with q, if it has one.
func (p *Process) forgetMQ(q *posixMQ) {
	q.mu.Lock()
	var tell func()
	if q.notify == p {
		tell = q.notifierLocked(2, &Thread{P: p}) // NOTIFY_REMOVED
	}
	q.mu.Unlock()
	if tell != nil {
		tell()
	}
}

// forgetMQs does that for all queues, when p ends.
func (p *Process) forgetMQs() {
	st := p.k.ipc()
	st.mu.Lock()
	qs := make([]*posixMQ, 0, len(st.mq))
	for _, q := range st.mq {
		qs = append(qs, q)
	}
	st.mu.Unlock()
	for _, q := range qs {
		p.forgetMQ(q)
	}
}

func (t *Thread) sysMqGetsetattr(fd int, newp, oldp uint64) uint64 {
	q, f, err := t.mqFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	le := binary.LittleEndian
	var nb [64]byte
	if newp != 0 {
		if t.P.MM.CopyIn(newp, nb[:]) != nil {
			return errno(EFAULT)
		}
		if le.Uint64(nb[:])&^O_NONBLOCK != 0 {
			return errno(EINVAL)
		}
	}
	q.mu.Lock()
	var b [64]byte
	for i, v := range []int{f.Flags() & O_NONBLOCK, q.maxMsgs, q.msgSize, len(q.msgs)} {
		le.PutUint64(b[8*i:], uint64(v))
	}
	q.mu.Unlock()
	if newp != 0 {
		f.SetFlags(f.Flags()&^O_NONBLOCK | int(le.Uint64(nb[:])))
	}
	if oldp != 0 {
		return errno(t.P.MM.CopyOut(oldp, b[:]))
	}
	return 0
}

func (t *Thread) msgSyscall(nr, a0, a1, a2, a3, a4 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	case SYS_MSGGET:
		return t.sysMsgget(int32(a0), i(a1)), true
	case SYS_MSGSND:
		return t.sysMsgsnd(i(a0), a1, a2, i(a3)), true
	case SYS_MSGRCV:
		return t.sysMsgrcv(i(a0), a1, a2, int64(a3), i(a4)), true
	case SYS_MSGCTL:
		return t.sysMsgctl(i(a0), i(a1), a2), true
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

// status is what /dev/mqueue shows of the queue, as Linux's mqueue file
// system: the bytes of its messages and who is to be told.
func (q *posixMQ) status() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	bytes := 0
	for _, m := range q.msgs {
		bytes += len(m.Data)
	}
	how, signo, pid := 0, 0, 0
	if q.notify != nil {
		how, signo, pid = q.how, q.signo, q.notify.PID
	}
	return fmt.Sprintf("QSIZE:%-10d NOTIFY:%-5d SIGNO:%-5d NOTIFY_PID:%-6d\n", bytes, how, signo, pid)
}

// mqueueDir is /dev/mqueue, with a file for each POSIX message queue.
func (k *Kernel) mqueueDir() *vfs.Inode {
	d := dirNode(func() map[string]*vfs.Inode {
		st := k.ipc()
		st.mu.Lock()
		qs := make(map[string]*posixMQ, len(st.mq))
		for n, q := range st.mq {
			qs[n] = q
		}
		st.mu.Unlock()
		m := make(map[string]*vfs.Inode, len(qs))
		for name, q := range qs {
			n := genText(q.status)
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
