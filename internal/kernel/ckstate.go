package kernel

// The parts of a checkpoint (checkpoint.go) that few programs have: file
// locks, message queues, seccomp filters, alarms on CPU clocks, and what the
// container has used of its limits.

import (
	"time"

	"github.com/shibukawa/bacon/internal/vfs"
)

type ckSched struct {
	Policy, Priority, Nice int
	Affinity               uint64
}

type ckSeccomp struct {
	Strict bool
	Prog   []bpfInsn
	Prev   int
}

// ckAlarm is an alarm on a CPU clock. Left is 0 if it is not armed.
type ckAlarm struct {
	Left, Interval time.Duration
}

// ckAlarmClock is the clock of an alarm: that of a thread or of a process.
type ckAlarmClock struct {
	P, T int
	User bool
}

type ckMsgQueue struct {
	ID                  int
	Key                 int32
	Mode, UID, GID      uint32
	CUID, CGID          uint32
	Msgs                []sysvMsg
	Limit               int
	LSPID, LRPID        int32
	Stime, Rtime, Ctime time.Time
}

type ckMQ struct {
	Name             string
	Mode, UID, GID   uint32
	MaxMsgs, MsgSize int
	Msgs             []posixMsg
	Notify           int // process
	How, Signo       int
	Value            uint64
	Netlink          int // file
	Cookie           []byte
}

// ckUsed is what the container has used of its limits so far.
type ckUsed struct {
	CPU            [3]time.Duration // of processes that are no more
	MemPeak        uint64
	OOMKills       uint64
	PidsMax        uint64
	Periods, Times uint64
	Waited         time.Duration
}

// ---- saving ----

func (s *saver) used() ckUsed {
	k := s.k
	u := ckUsed{MemPeak: k.memPeak.Load(), OOMKills: k.oomKills.Load()}
	u.Periods, u.Times, u.Waited = k.throttle.stat()
	k.mu.Lock()
	u.CPU, u.PidsMax = k.cpuGone.save(), k.pidsMax
	k.mu.Unlock()
	return u
}

func (c cpuTimes) save() [3]time.Duration { return [3]time.Duration{c.user, c.sys, c.file} }

func loadTimes(r [3]time.Duration) cpuTimes { return cpuTimes{r[0], r[1], r[2]} }

func (s *saver) seccomp(f *seccomp) int {
	if f == nil {
		return 0
	}
	if id, ok := s.seccomps[f]; ok {
		return id
	}
	prev := s.seccomp(f.prev)
	s.img.Seccomps = append(s.img.Seccomps, ckSeccomp{f.strict, f.prog, prev})
	id := len(s.img.Seccomps)
	s.seccomps[f] = id
	return id
}

func (s *saver) alarm(a *cpuAlarm) ckAlarm {
	if a == nil {
		return ckAlarm{}
	}
	left, interval := s.k.alarms.left(a)
	return ckAlarm{left, interval}
}

func (s *saver) alarmClock(a *cpuAlarm) *ckAlarmClock {
	r := &ckAlarmClock{User: a.user, P: s.proc(a.p)}
	if a.t != nil && !a.t.exited.Load() {
		r.T = s.thread(a.t)
	}
	return r
}

func (q *msgQueue) save() ckMsgQueue {
	return ckMsgQueue{
		ID: q.id, Key: q.key, Mode: q.mode, UID: q.uid, GID: q.gid, CUID: q.cuid, CGID: q.cgid,
		Msgs: append([]sysvMsg(nil), q.msgs...), Limit: q.limit, LSPID: q.lspid, LRPID: q.lrpid,
		Stime: q.stime, Rtime: q.rtime, Ctime: q.ctime,
	}
}

func (s *saver) mq(q *posixMQ) int {
	if id, ok := s.mqs[q]; ok {
		return id
	}
	s.img.MQs = append(s.img.MQs, ckMQ{})
	id := len(s.img.MQs)
	s.mqs[q] = id
	q.mu.Lock()
	r := ckMQ{
		Name: q.name, Mode: q.mode, UID: q.uid, GID: q.gid, MaxMsgs: q.maxMsgs, MsgSize: q.msgSize,
		Msgs: append([]posixMsg(nil), q.msgs...), How: q.how, Signo: q.signo, Value: q.value, Cookie: q.netlinkC,
	}
	p, nl := q.notify, q.netlink
	q.mu.Unlock()
	r.Notify, r.Netlink = s.proc(p), s.fileRef(nl)
	s.img.MQs[id-1] = r
	return id
}

// cgroupFile numbers the files of /sys/fs/cgroup for vfs.Saver.Ext, after
// extCgroup.
func (s *saver) cgroupFile(n *vfs.Inode) int {
	for i, name := range cgroupNames(s.k.cgRoot) {
		if s.k.cgRoot.Child(name) == n {
			return extCgroup + 1 + i
		}
	}
	return 0
}

// ---- restoring ----

func (k *Kernel) loadUsed(u ckUsed) {
	k.memPeak.Store(u.MemPeak)
	k.oomKills.Store(u.OOMKills)
	k.cpuGone, k.pidsMax = loadTimes(u.CPU), u.PidsMax
	k.throttle.periods, k.throttle.times, k.throttle.waited = u.Periods, u.Times, u.Waited
}

func (l *restorer) seccomp(id int) *seccomp {
	if id == 0 {
		return nil
	}
	if f := l.seccomps[id-1]; f != nil {
		return f
	}
	r := l.img.Seccomps[id-1]
	f := &seccomp{strict: r.Strict, prog: r.Prog, prev: l.seccomp(r.Prev)}
	l.seccomps[id-1] = f
	return f
}

// alarm arms an alarm once the kernel runs. get is called then.
func (l *restorer) alarm(r ckAlarm, get func() *cpuAlarm) {
	if r.Left > 0 {
		l.post = append(l.post, func() {
			a := get()
			l.k.alarms.arm(a, a.now()+r.Left, r.Interval)
		})
	}
}

func (r *ckMsgQueue) queue() *msgQueue {
	q := &msgQueue{
		id: r.ID, key: r.Key, mode: r.Mode, uid: r.UID, gid: r.GID, cuid: r.CUID, cgid: r.CGID,
		msgs: r.Msgs, limit: r.Limit, lspid: r.LSPID, lrpid: r.LRPID, stime: r.Stime, rtime: r.Rtime, ctime: r.Ctime,
	}
	for _, m := range q.msgs {
		q.bytes += len(m.Data)
	}
	return q
}

func (l *restorer) mq(id int) *posixMQ {
	if q := l.mqs[id-1]; q != nil {
		return q
	}
	r := &l.img.MQs[id-1]
	q := &posixMQ{
		name: r.Name, mode: r.Mode, uid: r.UID, gid: r.GID, maxMsgs: r.MaxMsgs, msgSize: r.MsgSize, msgs: r.Msgs,
		how: r.How, signo: r.Signo, value: r.Value, netlinkC: r.Cookie,
	}
	l.mqs[id-1] = q
	q.notify, q.netlink = l.proc(r.Notify), l.file(r.Netlink)
	return q
}
