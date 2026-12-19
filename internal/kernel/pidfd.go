package kernel

import (
	"encoding/binary"
	"fmt"

	. "github.com/shibukawa/bacon/internal/linux"
)

// pidfds (pidfd_open(2)): a descriptor that refers to a process, or with
// PIDFD_THREAD to a thread, however its ID is reused later. It becomes
// readable when the process has exited (the thread, for a thread's), and
// hangs up when it has been reaped. Signals go through pidfd_send_signal,
// descriptors come out with pidfd_getfd, and waitid(P_PIDFD) waits for it.

const (
	PIDFD_NONBLOCK = O_NONBLOCK
	PIDFD_THREAD   = O_EXCL

	PIDFD_SIGNAL_THREAD        = 1
	PIDFD_SIGNAL_THREAD_GROUP  = 2
	PIDFD_SIGNAL_PROCESS_GROUP = 4
)

type pidFD struct {
	fileBase
	p *Process
	t *Thread // PIDFD_THREAD; nil: the process
}

func (f *pidFD) Queue() *WaitQueue { return &f.p.exitQ }

// exited reports whether what f refers to has exited, and whether it has
// been reaped.
func (f *pidFD) exited() (exited, reaped bool) {
	f.p.mu.Lock()
	reaped = f.p.reaped
	f.p.mu.Unlock()
	if f.t != nil {
		return f.t.exited.Load() || reaped, reaped
	}
	select {
	case <-f.p.Done:
		return true, reaped
	default:
		return false, reaped
	}
}

func (f *pidFD) Readiness(mask uint32) uint32 {
	exited, reaped := f.exited()
	var r uint32
	if exited {
		r |= POLLIN | POLLRDNORM
	}
	if reaped {
		r |= POLLHUP
	}
	return r & (mask | POLLHUP)
}

func (f *pidFD) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFREG | 0o600, Nlink: 1, Blksize: 4096}, nil
}

// fdinfo is what /proc/PID/fdinfo adds for it (pidfd_get_pid of systemd
// reads it): -1 once it is gone.
func (f *pidFD) fdinfo() string {
	id := f.p.PID
	if f.t != nil {
		id = f.t.TID
	}
	if _, reaped := f.exited(); reaped {
		id = -1
	}
	return fmt.Sprintf("Pid:\t%d\nNSpid:\t%d\n", id, id)
}

// newPidFD makes a pidfd for p (and t), with flags of open(2).
func newPidFD(p *Process, t *Thread, flags int) *File {
	return NewFile(&pidFD{p: p, t: t}, nil, O_RDWR|flags&O_NONBLOCK, "anon_inode:[pidfd]")
}

func (t *Thread) sysPidfdOpen(pid, flags int) uint64 {
	if flags&^(PIDFD_NONBLOCK|PIDFD_THREAD) != 0 || pid <= 0 {
		return errno(EINVAL)
	}
	k := t.P.k
	var p *Process
	var th *Thread
	if flags&PIDFD_THREAD != 0 {
		if th = k.Thread(pid); th == nil {
			return errno(ESRCH)
		}
		p = th.P
	} else if p = k.Process(pid); p == nil {
		if k.Thread(pid) != nil {
			return errno(EINVAL) // not a thread group leader
		}
		return errno(ESRCH)
	}
	return t.newFD(newPidFD(p, th, flags), true)
}

// pidfdOf returns the pidfd behind fd.
func (t *Thread) pidfdOf(fd int) (*pidFD, uint32, error) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, 0, err
	}
	defer f.DecRef()
	pf, ok := f.Ops.(*pidFD)
	if !ok {
		return nil, 0, EBADF
	}
	return pf, f.flags.Load(), nil
}

func (t *Thread) sysPidfdSendSignal(fd, sig int, info uint64, flags uint32) uint64 {
	pf, _, err := t.pidfdOf(fd)
	if err != nil {
		return errno(err)
	}
	switch flags {
	case 0, PIDFD_SIGNAL_THREAD, PIDFD_SIGNAL_THREAD_GROUP, PIDFD_SIGNAL_PROCESS_GROUP:
	default:
		return errno(EINVAL)
	}
	if sig < 0 || sig > NSIG {
		return errno(EINVAL)
	}
	p := pf.p
	if _, reaped := pf.exited(); reaped || pf.t != nil && pf.t.exited.Load() {
		return errno(ESRCH)
	}
	si := SigInfo{Signo: sig, Code: SI_USER, PID: int32(t.P.PID), UID: t.P.Creds.UID}
	if info != 0 {
		raw := make([]byte, 128)
		if err := t.P.MM.CopyIn(info, raw); err != nil {
			return errno(EFAULT)
		}
		le := binary.LittleEndian
		if int(int32(le.Uint32(raw[0:]))) != sig {
			return errno(EINVAL)
		}
		// Only the kernel may say it is the kernel or tgkill, as for
		// rt_sigqueueinfo.
		if code := int32(le.Uint32(raw[8:])); p != t.P && (code >= 0 || code == SI_TKILL) {
			return errno(EPERM)
		}
		si = SigInfo{Signo: sig, Raw: raw}
	}
	// A thread's pidfd signals the thread unless asked otherwise, a
	// process's the process.
	thread := pf.t != nil && flags != PIDFD_SIGNAL_THREAD_GROUP && flags != PIDFD_SIGNAL_PROCESS_GROUP
	if flags == PIDFD_SIGNAL_THREAD && pf.t == nil {
		thread = true
	}
	if flags == PIDFD_SIGNAL_PROCESS_GROUP {
		return t.sysKill(-p.PGID, sig)
	}
	if !t.mayKill(p, sig) {
		return errno(EPERM)
	}
	if sig == 0 {
		return 0
	}
	switch {
	case thread && pf.t != nil:
		pf.t.signalThread(si)
	case thread:
		// The process's own thread: its leader.
		th := p.k.Thread(p.PID)
		if th == nil || th.P != p {
			return errno(ESRCH)
		}
		th.signalThread(si)
	default:
		p.signal(si)
	}
	return 0
}

func (t *Thread) sysPidfdGetfd(pidfd, fd int, flags uint32) uint64 {
	pf, _, err := t.pidfdOf(pidfd)
	if err != nil {
		return errno(err)
	}
	if flags != 0 {
		return errno(EINVAL)
	}
	p := pf.p
	if exited, _ := pf.exited(); exited {
		return errno(ESRCH)
	}
	if p != t.P {
		me, them := t.P.creds(), p.creds()
		if !me.mayInspect(&them) {
			return errno(EPERM)
		}
	}
	p.mu.Lock()
	fds := p.FDs
	p.mu.Unlock()
	if fds == nil {
		return errno(ESRCH)
	}
	f, err := fds.Get(fd)
	if err != nil {
		return errno(EBADF)
	}
	return t.newFD(f, true) // takes the reference that Get took
}

// pidfdWaitMatch is for waitid(P_PIDFD): the child to wait for, and whether
// the pidfd does not block.
func (t *Thread) pidfdWaitMatch(fd int) (*Process, bool, error) {
	pf, flags, err := t.pidfdOf(fd)
	if err != nil {
		return nil, false, err
	}
	return pf.p, flags&O_NONBLOCK != 0, nil
}
