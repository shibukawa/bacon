package kernel

import (
	"slices"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// File leases (F_SETLEASE, F_GETLEASE). A lease holder is told by a signal
// (SIGIO, or that of F_SETSIG) when another open or truncate conflicts with
// its lease: an open to write with any lease, any open with a write lease.
// The one that conflicts waits until the holder gives up or downgrades the
// lease, or lease-break-time has gone by, as in Linux.

const (
	F_SETLEASE = 1024
	F_GETLEASE = 1025

	capLease = 28

	leaseBreakTime = 45 * time.Second // /proc/sys/fs/lease-break-time
)

// leaseSet is the leases of an inode (vfs.Inode.Leases).
type leaseSet struct {
	mu     sync.Mutex
	leases []*lease
	q      WaitQueue // notified when a lease goes or changes
}

type lease struct {
	f   *File
	fd  int // of the F_SETLEASE, for the signal's si_fd
	typ int
	// breaking is the type that the lease is to become, while a break waits
	// for the holder; -1: none.
	breaking int
	deadline time.Time
}

var leaseMu sync.Mutex // guards vfs.Inode.Leases

// leaseRank orders the types by what they keep others from: none, writes,
// all.
func leaseRank(typ int) int {
	switch typ {
	case F_WRLCK:
		return 2
	case F_RDLCK:
		return 1
	}
	return 0
}

func leasesOf(n *vfs.Inode, make bool) *leaseSet {
	leaseMu.Lock()
	defer leaseMu.Unlock()
	ls, _ := n.Leases.(*leaseSet)
	if ls == nil && make {
		ls = &leaseSet{}
		n.Leases = ls
	}
	return ls
}

func (ls *leaseSet) find(f *File) *lease {
	for _, l := range ls.leases {
		if l.f == f {
			return l
		}
	}
	return nil
}

// remove drops f's lease, with ls.mu held. It reports whether there was one.
func (ls *leaseSet) remove(f *File) bool {
	i := slices.IndexFunc(ls.leases, func(l *lease) bool { return l.f == f })
	if i < 0 {
		return false
	}
	ls.leases = slices.Delete(ls.leases, i, i+1)
	return true
}

// fcntlLease is F_SETLEASE and F_GETLEASE on f, the file of descriptor fd.
func (t *Thread) fcntlLease(f *File, fd, cmd int, arg uint64) uint64 {
	n := f.Inode
	if n == nil || !n.IsReg() || f.Flags()&O_PATH != 0 {
		return errno(EINVAL)
	}
	if cmd == F_GETLEASE {
		ls := leasesOf(n, false)
		if ls == nil {
			return F_UNLCK
		}
		ls.mu.Lock()
		defer ls.mu.Unlock()
		if l := ls.find(f); l != nil {
			if l.breaking >= 0 {
				return uint64(l.breaking)
			}
			return uint64(l.typ)
		}
		return F_UNLCK
	}
	typ := int(arg)
	switch typ {
	case F_RDLCK, F_WRLCK, F_UNLCK:
	default:
		return errno(EINVAL)
	}
	if uid, _ := t.creds(); uid != n.UID && !t.capable(capLease) {
		return errno(EACCES)
	}
	ls := leasesOf(n, true)
	ls.mu.Lock()
	defer ls.mu.Unlock()
	defer ls.q.Notify()
	if typ == F_UNLCK {
		if !ls.remove(f) {
			return errno(EAGAIN)
		}
		return 0
	}
	// What else has the file open, besides f itself.
	writers := n.Writers()
	if f.Writable() {
		writers--
	}
	others := n.Opens() - 1
	for _, l := range ls.leases {
		if l.f != f && (typ == F_WRLCK || l.typ == F_WRLCK) {
			return errno(EAGAIN)
		}
	}
	switch {
	case typ == F_RDLCK && (f.Writable() || writers > 0):
		return errno(EAGAIN) // a read lease is for a file that nobody writes
	case typ == F_WRLCK && (writers > 0 || others > 0):
		return errno(EAGAIN) // a write lease, for a file open nowhere else
	}
	l := ls.find(f)
	if l == nil {
		l = &lease{f: f, breaking: -1}
		ls.leases = append(ls.leases, l)
		f.leased.Store(true)
	}
	l.fd, l.typ = fd, typ
	if l.breaking >= 0 && leaseRank(typ) <= leaseRank(l.breaking) {
		l.breaking = -1 // downgraded as far as the break wanted
	}
	// The signals go to the holder, as Linux's __f_setown.
	f.setOwner(fileOwner{typ: F_OWNER_PID, id: int32(t.P.PID)})
	return 0
}

// breakLeases is the break of the leases on n that an open (write: to
// write) or a truncate (write) conflicts with. It tells their holders and
// waits for them, but for a non-blocking open: EAGAIN.
func (t *Thread) breakLeases(n *vfs.Inode, write, nonblock bool) error {
	ls := leasesOf(n, false)
	if ls == nil {
		return nil
	}
	want := F_RDLCK // what a lease may stay
	if write {
		want = F_UNLCK
	}
	conflicts := func() []*lease {
		var out []*lease
		for _, l := range ls.leases {
			if leaseRank(l.typ) > leaseRank(want) {
				out = append(out, l)
			}
		}
		return out
	}
	ch := make(chan struct{}, 1)
	ls.q.Subscribe(ch)
	defer ls.q.Unsubscribe(ch)
	for {
		ls.mu.Lock()
		cs := conflicts()
		if len(cs) == 0 {
			ls.mu.Unlock()
			return nil
		}
		now := time.Now()
		wait := leaseBreakTime
		pending := false
		for _, l := range cs {
			if l.breaking < 0 || leaseRank(want) < leaseRank(l.breaking) {
				l.breaking = want
				l.deadline = now.Add(leaseBreakTime)
				t.P.k.sendIOSignal(l.f.owner(), l.fd, POLLIN|POLLOUT)
			}
			if !now.Before(l.deadline) {
				// The holder took too long: the lease goes, as Linux.
				if want == F_UNLCK {
					ls.remove(l.f)
				} else {
					l.typ, l.breaking = want, -1
				}
				continue
			}
			pending = true
			wait = min(wait, l.deadline.Sub(now))
		}
		ls.mu.Unlock()
		if !pending {
			ls.q.Notify()
			continue
		}
		if nonblock {
			return EAGAIN
		}
		if err := t.Block(ch, wait); err == EINTR {
			return EINTR
		}
	}
}

// dropLeases removes the leases of f, whose last descriptor is closed.
func (f *File) dropLeases() {
	if !f.leased.Load() || f.Inode == nil {
		return
	}
	if ls := leasesOf(f.Inode, false); ls != nil {
		ls.mu.Lock()
		ls.remove(f)
		ls.mu.Unlock()
		ls.q.Notify()
	}
}
