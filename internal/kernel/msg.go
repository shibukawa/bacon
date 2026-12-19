package kernel

import (
	"encoding/binary"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// ---- System V message queues ----

const (
	MSG_STAT     = 11
	MSG_INFO     = 12
	MSG_STAT_ANY = 13
	MSG_NOERROR  = 0o10000
	MSG_EXCEPT   = 0o20000
	MSG_COPY     = 0o40000

	capIPCOwner     = 15
	capSysResource  = 24
	msgMax          = 8192  // MSGMAX: largest message
	msgMnb          = 16384 // MSGMNB: default size of a queue
	msgMni          = 32000 // MSGMNI: most queues
	ipcPermRead     = 4
	ipcPermWrite    = 2
	msqidDsSize     = 120 // struct msqid64_ds
	msginfoSize     = 32  // struct msginfo
	ipcPermSize     = 48  // struct ipc64_perm
	sysvMsgTypeSize = 8   // the long before the text
)

type sysvMsg struct {
	typ  int64
	data []byte
}

type msgQueue struct {
	id                   int
	key                  int32
	mode                 uint32
	uid, gid, cuid, cgid uint32
	msgs                 []sysvMsg
	bytes                int
	qbytes               int
	lspid, lrpid         int32
	stime, rtime, ctime  time.Time
	removed              bool
	q                    WaitQueue
}

// ipcAllowed is ipcperms(): may the thread read (4) or write (2) an object
// with these owners and mode?
func (t *Thread) ipcAllowed(uid, gid, cuid, cgid, mode uint32, want uint32) bool {
	c := t.P.Creds
	var bits uint32
	switch {
	case c.EUID == uid || c.EUID == cuid:
		bits = mode >> 6
	case t.inGroup(gid) || t.inGroup(cgid):
		bits = mode >> 3
	default:
		bits = mode
	}
	return bits&want == want || t.capable(capIPCOwner)
}

func (t *Thread) inGroup(g uint32) bool {
	c := t.P.Creds
	if c.EGID == g {
		return true
	}
	for _, x := range c.Groups {
		if x == g {
			return true
		}
	}
	return false
}

// isIPCOwner is for IPC_SET and IPC_RMID: the owner, the creator or
// CAP_SYS_ADMIN.
func (t *Thread) isIPCOwner(uid, cuid uint32) bool {
	e := t.P.Creds.EUID
	return e == uid || e == cuid || t.capable(capSysAdmin)
}

func (t *Thread) sysMsgget(key int32, flags int) uint64 {
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	if key != IPC_PRIVATE {
		for _, q := range st.msg {
			if q.key == key {
				if flags&IPC_CREAT != 0 && flags&IPC_EXCL != 0 {
					return errno(EEXIST)
				}
				want := uint32(flags) & 0o777
				if want != 0 && !t.ipcAllowed(q.uid, q.gid, q.cuid, q.cgid, q.mode, (want>>6|want>>3|want)&7) {
					return errno(EACCES)
				}
				return uint64(q.id)
			}
		}
		if flags&IPC_CREAT == 0 {
			return errno(ENOENT)
		}
	}
	if len(st.msg) >= msgMni {
		return errno(ENOSPC)
	}
	id := st.nextID
	st.nextID++
	c := t.P.Creds
	st.msg[id] = &msgQueue{id: id, key: key, mode: uint32(flags) & 0o777, uid: c.EUID, gid: c.EGID,
		cuid: c.EUID, cgid: c.EGID, qbytes: msgMnb, ctime: time.Now()}
	return uint64(id)
}

func (t *Thread) sysMsgsnd(id int, msgp, size uint64, flags int) uint64 {
	if int64(size) < 0 || size > msgMax {
		return errno(EINVAL)
	}
	b := make([]byte, sysvMsgTypeSize+size)
	if err := t.P.MM.CopyIn(msgp, b); err != nil {
		return errno(EFAULT)
	}
	typ := int64(binary.LittleEndian.Uint64(b))
	if typ < 1 {
		return errno(EINVAL)
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	q := st.msg[id]
	st.mu.Unlock()
	if q == nil {
		return errno(EINVAL)
	}
	ch := make(chan struct{}, 1)
	q.q.Subscribe(ch)
	defer q.q.Unsubscribe(ch)
	for {
		st.mu.Lock()
		if q.removed {
			st.mu.Unlock()
			return errno(EIDRM)
		}
		if !t.ipcAllowed(q.uid, q.gid, q.cuid, q.cgid, q.mode, ipcPermWrite) {
			st.mu.Unlock()
			return errno(EACCES)
		}
		// Linux counts the messages against the size too.
		if q.bytes+int(size) <= q.qbytes && len(q.msgs)+1 <= q.qbytes {
			q.msgs = append(q.msgs, sysvMsg{typ: typ, data: b[sysvMsgTypeSize:]})
			q.bytes += int(size)
			q.lspid, q.stime = int32(t.P.PID), time.Now()
			st.mu.Unlock()
			q.q.Notify()
			return 0
		}
		st.mu.Unlock()
		if flags&IPC_NOWAIT != 0 {
			return errno(EAGAIN)
		}
		// Never restarted after a signal handler (signal(7)).
		if err := t.Block(ch, -1); err == EINTR {
			return errno(EINTR)
		}
	}
}

// pick returns the index of the message that msgrcv takes, -1 for none.
func (q *msgQueue) pick(typ int64, flags int) int {
	best := -1
	for i, m := range q.msgs {
		switch {
		case flags&MSG_COPY != 0:
			if int64(i) == typ {
				return i
			}
		case typ == 0:
			return i
		case typ > 0 && flags&MSG_EXCEPT != 0:
			if m.typ != typ {
				return i
			}
		case typ > 0:
			if m.typ == typ {
				return i
			}
		default: // the lowest type up to -typ
			if m.typ <= -typ && (best < 0 || m.typ < q.msgs[best].typ) {
				best = i
			}
		}
	}
	return best
}

func (t *Thread) sysMsgrcv(id int, msgp, size uint64, typ int64, flags int) uint64 {
	if int64(size) < 0 {
		return errno(EINVAL)
	}
	if flags&MSG_COPY != 0 && (flags&IPC_NOWAIT == 0 || flags&MSG_EXCEPT != 0) {
		return errno(EINVAL)
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	q := st.msg[id]
	st.mu.Unlock()
	if q == nil {
		return errno(EINVAL)
	}
	ch := make(chan struct{}, 1)
	q.q.Subscribe(ch)
	defer q.q.Unsubscribe(ch)
	for {
		st.mu.Lock()
		if q.removed {
			st.mu.Unlock()
			return errno(EIDRM)
		}
		if !t.ipcAllowed(q.uid, q.gid, q.cuid, q.cgid, q.mode, ipcPermRead) {
			st.mu.Unlock()
			return errno(EACCES)
		}
		if i := q.pick(typ, flags); i >= 0 {
			m := q.msgs[i]
			if uint64(len(m.data)) > size && flags&MSG_NOERROR == 0 {
				st.mu.Unlock()
				return errno(E2BIG)
			}
			if flags&MSG_COPY == 0 {
				q.msgs = append(q.msgs[:i:i], q.msgs[i+1:]...)
				q.bytes -= len(m.data)
				q.lrpid, q.rtime = int32(t.P.PID), time.Now()
			}
			st.mu.Unlock()
			q.q.Notify()
			data := m.data[:min(uint64(len(m.data)), size)]
			b := make([]byte, sysvMsgTypeSize+len(data))
			binary.LittleEndian.PutUint64(b, uint64(m.typ))
			copy(b[sysvMsgTypeSize:], data)
			if err := t.P.MM.CopyOut(msgp, b); err != nil {
				return errno(EFAULT) // the message is gone, as on Linux
			}
			return uint64(len(data))
		}
		st.mu.Unlock()
		if flags&IPC_NOWAIT != 0 {
			return errno(ENOMSG)
		}
		if err := t.Block(ch, -1); err == EINTR {
			return errno(EINTR)
		}
	}
}

func (t *Thread) sysMsgctl(id, cmd int, buf uint64) uint64 {
	cmd &^= 0x100 // IPC_64
	st := t.P.k.ipc()
	le := binary.LittleEndian
	if cmd == IPC_INFO || cmd == MSG_INFO {
		b := make([]byte, msginfoSize)
		st.mu.Lock()
		pool, mapped, tql := 32000, 32000, 32000
		high := 0
		if cmd == MSG_INFO {
			pool, mapped, tql = len(st.msg), 0, 0
			for _, q := range st.msg {
				mapped += len(q.msgs)
				tql += q.bytes
			}
		}
		for id := range st.msg {
			high = max(high, id)
		}
		st.mu.Unlock()
		for i, v := range []int{pool, mapped, msgMax, msgMnb, msgMni, 16, tql} {
			le.PutUint32(b[4*i:], uint32(v))
		}
		le.PutUint16(b[28:], 0xffff)
		if err := t.P.MM.CopyOut(buf, b); err != nil {
			return errno(EFAULT)
		}
		return uint64(high)
	}
	var in []byte
	if cmd == IPC_SET {
		in = make([]byte, msqidDsSize)
		if err := t.P.MM.CopyIn(buf, in); err != nil {
			return errno(EFAULT)
		}
	}
	st.mu.Lock()
	q := st.msg[id]
	if q == nil {
		st.mu.Unlock()
		return errno(EINVAL)
	}
	switch cmd {
	case IPC_STAT, MSG_STAT, MSG_STAT_ANY:
		if cmd != MSG_STAT_ANY && !t.ipcAllowed(q.uid, q.gid, q.cuid, q.cgid, q.mode, ipcPermRead) {
			st.mu.Unlock()
			return errno(EACCES)
		}
		b := make([]byte, msqidDsSize)
		le.PutUint32(b[0:], uint32(q.key))
		le.PutUint32(b[4:], q.uid)
		le.PutUint32(b[8:], q.gid)
		le.PutUint32(b[12:], q.cuid)
		le.PutUint32(b[16:], q.cgid)
		le.PutUint32(b[20:], q.mode)
		le.PutUint64(b[48:], uint64(unixOrZero(q.stime)))
		le.PutUint64(b[56:], uint64(unixOrZero(q.rtime)))
		le.PutUint64(b[64:], uint64(unixOrZero(q.ctime)))
		le.PutUint64(b[72:], uint64(q.bytes))
		le.PutUint64(b[80:], uint64(len(q.msgs)))
		le.PutUint64(b[88:], uint64(q.qbytes))
		le.PutUint32(b[96:], uint32(q.lspid))
		le.PutUint32(b[100:], uint32(q.lrpid))
		st.mu.Unlock()
		if err := t.P.MM.CopyOut(buf, b); err != nil {
			return errno(EFAULT)
		}
		if cmd == IPC_STAT {
			return 0
		}
		return uint64(id)
	case IPC_SET:
		defer st.mu.Unlock()
		if !t.isIPCOwner(q.uid, q.cuid) {
			return errno(EPERM)
		}
		qb := int(le.Uint64(in[88:]))
		if qb > msgMnb && qb > q.qbytes && !t.capable(capSysResource) {
			return errno(EPERM)
		}
		if qb <= 0 {
			return errno(EINVAL)
		}
		q.qbytes = qb
		q.uid, q.gid = le.Uint32(in[4:]), le.Uint32(in[8:])
		q.mode = le.Uint32(in[20:]) & 0o777
		q.ctime = time.Now()
		go q.q.Notify() // senders may fit now
		return 0
	case IPC_RMID:
		defer st.mu.Unlock()
		if !t.isIPCOwner(q.uid, q.cuid) {
			return errno(EPERM)
		}
		q.removed = true
		delete(st.msg, id)
		go q.q.Notify()
		return 0
	}
	st.mu.Unlock()
	return errno(EINVAL)
}
