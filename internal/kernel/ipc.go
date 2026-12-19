package kernel

import (
	"encoding/binary"
	"runtime"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
)

const (
	IPC_PRIVATE = 0
	IPC_CREAT   = 0o1000
	IPC_EXCL    = 0o2000
	IPC_NOWAIT  = 0o4000
	IPC_RMID    = 0
	IPC_SET     = 1
	IPC_STAT    = 2
	IPC_INFO    = 3
	SHM_RDONLY  = 0o10000
	SHM_RND     = 0o20000
	SHM_STAT    = 13
	SHM_INFO    = 14
	SHM_LOCK    = 11
	SHM_UNLOCK  = 12
	SHM_DEST    = 0o1000 // mode flag: marked for destruction
)

type shmSeg struct {
	id      int
	key     int32
	size    uint64
	obj     *mm.SharedObject
	mode    uint32
	uid     uint32
	gid     uint32
	cuid    uint32
	cgid    uint32
	cpid    int32
	lpid    int32
	nattch  int
	removed bool
	atime   time.Time
	dtime   time.Time
	ctime   time.Time
}

type ipcState struct {
	mu     sync.Mutex
	shm    map[int]*shmSeg
	nextID int
	sem    map[int]*semSet
	msg    map[int]*msgQueue
	mq     map[string]*posixMQ // by name
}

func (k *Kernel) ipc() *ipcState {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ipcs == nil {
		k.ipcs = &ipcState{shm: map[int]*shmSeg{}, sem: map[int]*semSet{}, nextID: 1}
	}
	return k.ipcs
}

func (t *Thread) sysShmget(key int32, size uint64, flags int) uint64 {
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	if key != IPC_PRIVATE {
		for _, s := range st.shm {
			if s.key == key && !s.removed {
				if flags&IPC_CREAT != 0 && flags&IPC_EXCL != 0 {
					return errno(EEXIST)
				}
				if size > s.size {
					return errno(EINVAL)
				}
				return uint64(s.id)
			}
		}
		if flags&IPC_CREAT == 0 {
			return errno(ENOENT)
		}
	}
	if size == 0 || size > 1<<36 {
		return errno(EINVAL)
	}
	id := st.nextID
	st.nextID++
	now := time.Now()
	c := t.P.Creds
	st.shm[id] = &shmSeg{
		id: id, key: key, size: size, obj: mm.NewSharedObject(t.P.k.M.Mem, nil),
		mode: uint32(flags) & 0o777, uid: c.EUID, gid: c.EGID, cuid: c.EUID, cgid: c.EGID,
		cpid: int32(t.P.PID), ctime: now,
	}
	return uint64(id)
}

func (t *Thread) sysShmat(id int, addr uint64, flags int) uint64 {
	st := t.P.k.ipc()
	st.mu.Lock()
	s := st.shm[id]
	if s == nil || s.removed && s.nattch == 0 {
		st.mu.Unlock()
		return errno(EINVAL)
	}
	s.nattch++
	s.atime = time.Now()
	s.lpid = int32(t.P.PID)
	st.mu.Unlock()
	prot := mm.PROT_READ | mm.PROT_WRITE
	if flags&SHM_RDONLY != 0 {
		prot = mm.PROT_READ
	}
	mflags := mm.MAP_SHARED
	if addr != 0 {
		if flags&SHM_RND != 0 {
			addr &^= 0xFFFF
		}
		mflags |= mm.MAP_FIXED
	}
	a, err := t.P.MM.Mmap(addr, s.size, prot, mflags, nil, 0, s.obj, "/SYSV"+itoa(int(s.key)))
	if err != nil {
		st.mu.Lock()
		s.nattch--
		st.mu.Unlock()
		return errno(err)
	}
	t.P.mu.Lock()
	if t.P.shmAtt == nil {
		t.P.shmAtt = map[uint64]*shmSeg{}
	}
	t.P.shmAtt[a] = s
	t.P.mu.Unlock()
	return a
}

func (st *ipcState) detach(s *shmSeg, pid int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s.nattch--
	s.dtime = time.Now()
	s.lpid = int32(pid)
	if s.removed && s.nattch <= 0 {
		delete(st.shm, s.id)
		s.obj.Release()
	}
}

func (t *Thread) sysShmdt(addr uint64) uint64 {
	p := t.P
	p.mu.Lock()
	s := p.shmAtt[addr]
	delete(p.shmAtt, addr)
	p.mu.Unlock()
	if s == nil {
		return errno(EINVAL)
	}
	p.MM.Munmap(addr, (s.size+4095)&^4095)
	p.k.ipc().detach(s, p.PID)
	return 0
}

// detachAllShm runs at exec/exit.
func (p *Process) detachAllShm() {
	p.mu.Lock()
	att := p.shmAtt
	p.shmAtt = nil
	p.mu.Unlock()
	if len(att) == 0 {
		return
	}
	st := p.k.ipc()
	for _, s := range att {
		st.detach(s, p.PID)
	}
}

// forkShm copies attachments into a child.
func (p *Process) forkShm(child *Process) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.shmAtt) == 0 {
		return
	}
	st := p.k.ipc()
	st.mu.Lock()
	child.shmAtt = map[uint64]*shmSeg{}
	for a, s := range p.shmAtt {
		child.shmAtt[a] = s
		s.nattch++
	}
	st.mu.Unlock()
}

func (t *Thread) sysShmctl(id, cmd int, buf uint64) uint64 {
	st := t.P.k.ipc()
	cmd &^= 0x100 // IPC_64
	if cmd == IPC_INFO || cmd == SHM_INFO {
		b := make([]byte, 128)
		le := binary.LittleEndian
		le.PutUint64(b[0:], 1<<36)  // shmmax
		le.PutUint64(b[8:], 1)      // shmmin
		le.PutUint64(b[16:], 4096)  // shmmni
		le.PutUint64(b[24:], 4096)  // shmseg
		le.PutUint64(b[32:], 1<<24) // shmall
		if buf != 0 {
			t.P.MM.CopyOut(buf, b[:72])
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		max := 0
		for id := range st.shm {
			if id > max {
				max = id
			}
		}
		return uint64(max)
	}
	st.mu.Lock()
	s := st.shm[id]
	if s == nil {
		st.mu.Unlock()
		return errno(EINVAL)
	}
	defer st.mu.Unlock()
	switch cmd {
	case IPC_STAT, SHM_STAT:
		b := make([]byte, 112)
		le := binary.LittleEndian
		le.PutUint32(b[0:], uint32(s.key))
		le.PutUint32(b[4:], s.uid)
		le.PutUint32(b[8:], s.gid)
		le.PutUint32(b[12:], s.cuid)
		le.PutUint32(b[16:], s.cgid)
		mode := s.mode
		if s.removed {
			mode |= SHM_DEST
		}
		le.PutUint32(b[20:], mode)
		le.PutUint64(b[48:], s.size)
		le.PutUint64(b[56:], uint64(unixOrZero(s.atime)))
		le.PutUint64(b[64:], uint64(unixOrZero(s.dtime)))
		le.PutUint64(b[72:], uint64(unixOrZero(s.ctime)))
		le.PutUint32(b[80:], uint32(s.cpid))
		le.PutUint32(b[84:], uint32(s.lpid))
		le.PutUint64(b[88:], uint64(s.nattch))
		if err := t.P.MM.CopyOut(buf, b); err != nil {
			return errno(EFAULT)
		}
		return 0
	case IPC_SET:
		b := make([]byte, 48)
		if err := t.P.MM.CopyIn(buf, b); err != nil {
			return errno(EFAULT)
		}
		le := binary.LittleEndian
		s.uid, s.gid = le.Uint32(b[4:]), le.Uint32(b[8:])
		s.mode = le.Uint32(b[20:]) & 0o777
		s.ctime = time.Now()
		return 0
	case IPC_RMID:
		s.removed = true
		if s.nattch <= 0 {
			delete(st.shm, s.id)
			s.obj.Release()
		}
		return 0
	case SHM_LOCK, SHM_UNLOCK:
		return 0
	}
	return errno(EINVAL)
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// ---- System V semaphores ----

type semSet struct {
	id      int
	key     int32
	vals    []int
	pids    []int32
	mode    uint32
	uid     uint32
	gid     uint32
	q       WaitQueue
	ctime   time.Time
	otime   time.Time
	removed bool
	undo    map[*Process][]int // SEM_UNDO: what to add when the process ends
}

const SEM_UNDO = 0x1000

func (t *Thread) sysSemget(key int32, nsems, flags int) uint64 {
	st := t.P.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	if key != IPC_PRIVATE {
		for _, s := range st.sem {
			if s.key == key {
				if flags&IPC_CREAT != 0 && flags&IPC_EXCL != 0 {
					return errno(EEXIST)
				}
				if nsems > len(s.vals) {
					return errno(EINVAL)
				}
				return uint64(s.id)
			}
		}
		if flags&IPC_CREAT == 0 {
			return errno(ENOENT)
		}
	}
	if nsems <= 0 || nsems > 32000 {
		return errno(EINVAL)
	}
	id := st.nextID
	st.nextID++
	st.sem[id] = &semSet{id: id, key: key, vals: make([]int, nsems), pids: make([]int32, nsems),
		mode: uint32(flags) & 0o777, uid: t.P.Creds.EUID, gid: t.P.Creds.EGID, ctime: time.Now()}
	return uint64(id)
}

func (t *Thread) sysSemop(id int, sops uint64, nsops int, timeout uint64) uint64 {
	if nsops <= 0 || nsops > 500 {
		return errno(EINVAL)
	}
	b := make([]byte, 6*nsops)
	if err := t.P.MM.CopyIn(sops, b); err != nil {
		return errno(EFAULT)
	}
	d, err := t.readTimeout(timeout)
	if err != nil {
		return errno(err)
	}
	type op struct {
		num int
		op  int
		flg int
	}
	ops := make([]op, nsops)
	for i := range ops {
		ops[i] = op{int(binary.LittleEndian.Uint16(b[6*i:])), int(int16(binary.LittleEndian.Uint16(b[6*i+2:]))), int(int16(binary.LittleEndian.Uint16(b[6*i+4:])))}
	}
	st := t.P.k.ipc()
	st.mu.Lock()
	s := st.sem[id]
	st.mu.Unlock()
	if s == nil {
		return errno(EINVAL)
	}
	ch := make(chan struct{}, 1)
	s.q.Subscribe(ch)
	defer s.q.Unsubscribe(ch)
	dl := deadlineFrom(d)
	for {
		st.mu.Lock()
		if s.removed {
			st.mu.Unlock()
			return errno(EINVAL)
		}
		ok := true
		nowait := false
		for _, o := range ops {
			if o.num >= len(s.vals) {
				st.mu.Unlock()
				return errno(EFBIG)
			}
			if o.op < 0 && s.vals[o.num]+o.op < 0 || o.op == 0 && s.vals[o.num] != 0 {
				ok = false
				nowait = o.flg&IPC_NOWAIT != 0
				break
			}
		}
		if ok {
			for _, o := range ops {
				s.vals[o.num] += o.op
				s.pids[o.num] = int32(t.P.PID)
				if o.flg&SEM_UNDO != 0 && o.op != 0 {
					if s.undo == nil {
						s.undo = map[*Process][]int{}
					}
					if s.undo[t.P] == nil {
						s.undo[t.P] = make([]int, len(s.vals))
					}
					s.undo[t.P][o.num] -= o.op
				}
			}
			s.otime = time.Now()
			st.mu.Unlock()
			s.q.Notify()
			return 0
		}
		st.mu.Unlock()
		if nowait {
			return errno(EAGAIN)
		}
		rem := dl.remaining()
		if rem == 0 {
			return errno(EAGAIN)
		}
		if err := t.Block(ch, rem); err == EINTR {
			return errno(EINTR)
		}
	}
}

// undoSems applies what SEM_UNDO promised, when p ends.
func (p *Process) undoSems() {
	st := p.k.ipc()
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.sem {
		u := s.undo[p]
		if u == nil {
			continue
		}
		delete(s.undo, p)
		for i, d := range u {
			s.vals[i] = max(s.vals[i]+d, 0)
		}
		s.q.Notify()
	}
}

func (t *Thread) sysSemctl(id, num, cmd int, arg uint64) uint64 {
	const (
		GETPID   = 11
		GETVAL   = 12
		GETALL   = 13
		GETNCNT  = 14
		GETZCNT  = 15
		SETVAL   = 16
		SETALL   = 17
		SEM_STAT = 18
		SEM_INFO = 19
	)
	cmd &^= 0x100
	st := t.P.k.ipc()
	st.mu.Lock()
	s := st.sem[id]
	if s == nil && cmd != IPC_INFO && cmd != SEM_INFO {
		st.mu.Unlock()
		return errno(EINVAL)
	}
	defer st.mu.Unlock()
	switch cmd {
	case GETVAL, GETPID, GETNCNT, GETZCNT, SETVAL:
		if num < 0 || num >= len(s.vals) {
			return errno(EINVAL)
		}
	}
	switch cmd {
	case IPC_RMID:
		s.removed = true
		delete(st.sem, id)
		go s.q.Notify()
		return 0
	case GETVAL:
		return uint64(s.vals[num])
	case GETPID:
		return uint64(s.pids[num])
	case GETNCNT, GETZCNT:
		return 0
	case SETVAL:
		s.vals[num] = int(int32(arg))
		s.pids[num] = int32(t.P.PID)
		for _, u := range s.undo {
			u[num] = 0
		}
		go s.q.Notify()
		return 0
	case GETALL:
		b := make([]byte, 2*len(s.vals))
		for i, v := range s.vals {
			binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
		}
		return errno(t.P.MM.CopyOut(arg, b))
	case SETALL:
		b := make([]byte, 2*len(s.vals))
		if err := t.P.MM.CopyIn(arg, b); err != nil {
			return errno(EFAULT)
		}
		for i := range s.vals {
			s.vals[i] = int(binary.LittleEndian.Uint16(b[2*i:]))
		}
		s.undo = nil
		go s.q.Notify()
		return 0
	case IPC_STAT, SEM_STAT:
		b := make([]byte, 104)
		le := binary.LittleEndian
		le.PutUint32(b[0:], uint32(s.key))
		le.PutUint32(b[4:], s.uid)
		le.PutUint32(b[8:], s.gid)
		le.PutUint32(b[12:], s.uid)
		le.PutUint32(b[16:], s.gid)
		le.PutUint32(b[20:], s.mode)
		le.PutUint64(b[48:], uint64(unixOrZero(s.otime)))
		if runtime.GOARCH == "amd64" { // has a pad after each time
			le.PutUint64(b[64:], uint64(unixOrZero(s.ctime)))
			le.PutUint64(b[80:], uint64(len(s.vals)))
		} else {
			le.PutUint64(b[56:], uint64(unixOrZero(s.ctime)))
			le.PutUint64(b[64:], uint64(len(s.vals)))
		}
		return errno(t.P.MM.CopyOut(arg, b))
	case IPC_SET:
		return 0
	case IPC_INFO, SEM_INFO:
		b := make([]byte, 40)
		le := binary.LittleEndian
		for i, v := range []uint32{1024000, 32000, 1024000000, 500, 32000, 32000, 500, 32767, 32767, 32767} {
			le.PutUint32(b[4*i:], v)
		}
		t.P.MM.CopyOut(arg, b)
		return 0
	}
	return errno(EINVAL)
}

func (t *Thread) ipcSyscall(nr, a0, a1, a2, a3, a4 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	case SYS_SHMGET:
		return t.sysShmget(int32(a0), a1, i(a2)), true
	case SYS_SHMAT:
		return t.sysShmat(i(a0), a1, i(a2)), true
	case SYS_SHMDT:
		return t.sysShmdt(a0), true
	case SYS_SHMCTL:
		return t.sysShmctl(i(a0), i(a1), a2), true
	case SYS_SEMGET:
		return t.sysSemget(int32(a0), i(a1), i(a2)), true
	case SYS_SEMOP:
		return t.sysSemop(i(a0), a1, i(a2), 0), true
	case SYS_SEMTIMEDOP:
		return t.sysSemop(i(a0), a1, i(a2), a3), true
	case SYS_SEMCTL:
		return t.sysSemctl(i(a0), i(a1), i(a2), a3), true
	}
	return t.msgSyscall(nr, a0, a1, a2, a3, a4)
}
