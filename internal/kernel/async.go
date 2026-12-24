package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Signal-driven I/O: a file with O_ASYNC sends its owner (F_SETOWN,
// F_SETOWN_EX) SIGIO, or the signal of F_SETSIG, when it becomes ready, as
// Linux's kill_fasync does.

const (
	O_ASYNC = 0o20000

	F_SETOWN_EX = 15
	F_GETOWN_EX = 16

	F_OWNER_TID  = 0
	F_OWNER_PID  = 1
	F_OWNER_PGRP = 2

	// si_code of the signals of F_SETSIG.
	POLL_IN  = 1
	POLL_OUT = 2
	POLL_ERR = 4
	POLL_HUP = 6
)

// fileOwner is who gets the signals of a file: F_SETOWN and F_SETSIG.
type fileOwner struct {
	typ int32 // F_OWNER_*
	id  int32 // 0: nobody
	sig int32 // 0: SIGIO, without the fd and band
}

func (f *File) owner() fileOwner {
	f.asyncMu.Lock()
	defer f.asyncMu.Unlock()
	return f.own
}

func (f *File) setOwner(o fileOwner) {
	f.asyncMu.Lock()
	f.own.typ, f.own.id = o.typ, o.id
	f.asyncMu.Unlock()
}

func (f *File) setSig(sig int32) {
	f.asyncMu.Lock()
	f.own.sig = sig
	f.asyncMu.Unlock()
}

// setAsync turns signal-driven I/O on or off for f, the file of descriptor fd.
func (f *File) setAsync(k *Kernel, fd int, on bool) {
	f.asyncMu.Lock()
	defer f.asyncMu.Unlock()
	if !on {
		if f.asyncStop != nil {
			close(f.asyncStop)
			f.asyncStop = nil
		}
		return
	}
	q := f.Ops.Queue()
	if f.asyncStop != nil || q == nil {
		return
	}
	// As the wakeups of Linux: input for a file open to read, output for one
	// open to write.
	var mask uint32 = POLLERR | POLLHUP
	if f.Flags()&O_ACCMODE != O_WRONLY {
		mask |= POLLIN | POLLRDNORM
	}
	if f.Flags()&O_ACCMODE != O_RDONLY {
		mask |= POLLOUT | POLLWRNORM
	}
	stop := make(chan struct{})
	f.asyncStop = stop
	ch := make(chan struct{}, 1)
	q.SubscribeMask(ch, mask)
	go func() {
		defer q.Unsubscribe(ch)
		for {
			select {
			case <-stop:
				return
			case <-ch:
			}
			if band := f.Ops.Readiness(mask); band != 0 {
				k.sendIOSignal(f.owner(), fd, band)
			}
		}
	}()
}

// sendIOSignal is kill_fasync: the signal of a file that is ready (band).
func (k *Kernel) sendIOSignal(o fileOwner, fd int, band uint32) {
	if o.id == 0 {
		return
	}
	si := SigInfo{Signo: SIGIO, Code: SI_KERNEL}
	if o.sig != 0 {
		code := int32(POLL_IN)
		switch {
		case band&POLLERR != 0:
			code = POLL_ERR
		case band&POLLHUP != 0:
			code = POLL_HUP
		case band&POLLIN == 0 && band&POLLOUT != 0:
			code = POLL_OUT
		}
		si = SigInfo{Signo: int(o.sig), Code: code, FD: int32(fd), Band: int64(band)}
	}
	switch o.typ {
	case F_OWNER_PGRP:
		for _, p := range k.group(int(o.id)) {
			p.signal(si)
		}
	case F_OWNER_TID:
		k.mu.Lock()
		t := k.threads[int(o.id)]
		k.mu.Unlock()
		if t != nil {
			t.signalThread(si)
		}
	default:
		if p := k.Process(int(o.id)); p != nil {
			p.signal(si)
		}
	}
}

// fcntlOwner is F_SETOWN, F_GETOWN, F_SETOWN_EX, F_GETOWN_EX, F_SETSIG and
// F_GETSIG.
func (t *Thread) fcntlOwner(f *File, cmd int, arg uint64) uint64 {
	switch cmd {
	case F_SETOWN:
		id := int32(arg)
		if id < 0 {
			f.setOwner(fileOwner{typ: F_OWNER_PGRP, id: -id})
		} else {
			f.setOwner(fileOwner{typ: F_OWNER_PID, id: id})
		}
		return 0
	case F_GETOWN:
		o := f.owner()
		if o.typ == F_OWNER_PGRP {
			return uint64(int64(-o.id))
		}
		return uint64(int64(o.id))
	case F_SETOWN_EX:
		var b [8]byte
		if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
			return errno(EFAULT)
		}
		typ, id := int32(binary.LittleEndian.Uint32(b[0:])), int32(binary.LittleEndian.Uint32(b[4:]))
		if typ < F_OWNER_TID || typ > F_OWNER_PGRP || id < 0 {
			return errno(EINVAL)
		}
		f.setOwner(fileOwner{typ: typ, id: id})
		return 0
	case F_GETOWN_EX:
		o := f.owner()
		if o.id == 0 {
			o.typ = F_OWNER_PID
		}
		var b [8]byte
		binary.LittleEndian.PutUint32(b[0:], uint32(o.typ))
		binary.LittleEndian.PutUint32(b[4:], uint32(o.id))
		if err := t.P.MM.CopyOut(arg, b[:]); err != nil {
			return errno(EFAULT)
		}
		return 0
	case F_SETSIG:
		if arg > 64 {
			return errno(EINVAL)
		}
		f.setSig(int32(arg))
		return 0
	case F_GETSIG:
		return uint64(f.owner().sig)
	}
	return errno(EINVAL)
}
