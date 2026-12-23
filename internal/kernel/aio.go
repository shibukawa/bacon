package kernel

import (
	"encoding/binary"
	"sync"
	"sync/atomic"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
)

// Linux AIO (io_setup, io_submit, io_getevents and the rest), as libaio,
// InnoDB (MySQL, MariaDB), Seastar, QEMU and fio use it. io_submit does each
// request at once, with the read, write and sync calls of the file, and
// queues its completion for io_getevents: what Linux does for files that are
// not opened with O_DIRECT, and what is seen of it is the same. IOCB_CMD_POLL
// is not there.

// iocb opcodes.
const (
	iocbCmdPread   = 0
	iocbCmdPwrite  = 1
	iocbCmdFsync   = 2
	iocbCmdFdsync  = 3
	iocbCmdPoll    = 5
	iocbCmdNoop    = 6
	iocbCmdPreadv  = 7
	iocbCmdPwritev = 8

	iocbFlagResfd = 1

	aioMaxNr     = 65536 // /proc/sys/fs/aio-max-nr
	ioEventSize  = 32    // struct io_event
	iocbSize     = 64    // struct iocb
	aioRingHdrSz = 32    // struct aio_ring
)

// aioNr is /proc/sys/fs/aio-nr: the events of all contexts.
var aioNr atomic.Int64

type aioCtx struct {
	mu     sync.Mutex
	nr     int      // events it holds
	events [][]byte // completed, struct io_event each
	q      WaitQueue
	ring   uint64 // the [aio] mapping, which is the context's id
	size   uint64
	dead   bool
}

type aioTable struct {
	mu   sync.Mutex
	ctxs map[uint64]*aioCtx
}

func (p *Process) aioTab() *aioTable {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.aio == nil {
		p.aio = &aioTable{ctxs: map[uint64]*aioCtx{}}
	}
	return p.aio
}

func (p *Process) aioCtx(id uint64) *aioCtx {
	tab := p.aioTab()
	tab.mu.Lock()
	defer tab.mu.Unlock()
	return tab.ctxs[id]
}

// dropAIO forgets the process's contexts, at exec and exit. Their mappings go
// with the address space.
func (p *Process) dropAIO() {
	p.mu.Lock()
	tab := p.aio
	p.aio = nil
	p.mu.Unlock()
	if tab == nil {
		return
	}
	tab.mu.Lock()
	defer tab.mu.Unlock()
	for _, c := range tab.ctxs {
		c.mu.Lock()
		c.dead = true
		c.mu.Unlock()
		aioNr.Add(-int64(c.nr))
		c.q.Notify()
	}
}

func (t *Thread) aioSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	switch nr {
	case SYS_IO_SETUP:
		return t.sysIoSetup(int64(int32(a0)), a1), true
	case SYS_IO_DESTROY:
		return t.sysIoDestroy(a0), true
	case SYS_IO_SUBMIT:
		return t.sysIoSubmit(a0, int64(a1), a2), true
	case SYS_IO_CANCEL: // as Linux: the iocb is read first
		var key [4]byte
		if err := t.P.MM.CopyIn(a1+8, key[:]); err != nil {
			return errno(EFAULT), true
		}
		return errno(EINVAL), true // every request is done by io_submit: none to cancel
	case SYS_IO_GETEVENTS:
		return t.sysIoGetevents(a0, int64(a1), int64(a2), a3, a4, 0), true
	case SYS_IO_PGETEVENTS:
		return t.sysIoGetevents(a0, int64(a1), int64(a2), a3, a4, a5), true
	}
	return 0, false
}

func (t *Thread) sysIoSetup(nr int64, ctxp uint64) uint64 {
	p := t.P
	var b [8]byte
	if err := p.MM.CopyIn(ctxp, b[:]); err != nil {
		return errno(EFAULT)
	}
	if binary.LittleEndian.Uint64(b[:]) != 0 || nr <= 0 {
		return errno(EINVAL)
	}
	if nr > aioMaxNr || aioNr.Add(nr) > aioMaxNr {
		if nr <= aioMaxNr {
			aioNr.Add(-nr)
		}
		return errno(EAGAIN)
	}
	// The ring of Linux, which libaio looks at: without its magic number
	// libaio asks io_getevents.
	size := (aioRingHdrSz + uint64(nr)*ioEventSize + 4095) &^ 4095
	ring, err := p.MM.MapAnon(0, size, mm.PROT_READ|mm.PROT_WRITE, false, "[aio]")
	if err != nil {
		aioNr.Add(-nr)
		return errno(ENOMEM)
	}
	binary.LittleEndian.PutUint64(b[:], ring)
	if err := p.MM.CopyOut(ctxp, b[:]); err != nil {
		p.MM.Munmap(ring, size)
		aioNr.Add(-nr)
		return errno(EFAULT)
	}
	tab := p.aioTab()
	tab.mu.Lock()
	tab.ctxs[ring] = &aioCtx{nr: int(nr), ring: ring, size: size}
	tab.mu.Unlock()
	return 0
}

func (t *Thread) sysIoDestroy(id uint64) uint64 {
	p := t.P
	tab := p.aioTab()
	tab.mu.Lock()
	c := tab.ctxs[id]
	delete(tab.ctxs, id)
	tab.mu.Unlock()
	if c == nil {
		return errno(EINVAL)
	}
	c.mu.Lock()
	c.dead = true
	c.mu.Unlock()
	c.q.Notify()
	aioNr.Add(-int64(c.nr))
	p.MM.Munmap(c.ring, c.size)
	return 0
}

func (t *Thread) sysIoSubmit(id uint64, nr int64, iocbpp uint64) uint64 {
	c := t.P.aioCtx(id)
	if c == nil || nr < 0 {
		return errno(EINVAL)
	}
	for i := int64(0); i < nr; i++ {
		err := t.aioDo(c, iocbpp+uint64(i)*8)
		if err != nil {
			if i == 0 {
				return errno(err)
			}
			return uint64(i)
		}
	}
	return uint64(nr)
}

// aioDo does the request whose iocb pointer is at at, and queues its
// completion. An error is the request's: io_submit fails with it.
func (t *Thread) aioDo(c *aioCtx, at uint64) error {
	p := t.P
	le := binary.LittleEndian
	var pb [8]byte
	if err := p.MM.CopyIn(at, pb[:]); err != nil {
		return EFAULT
	}
	ptr := le.Uint64(pb[:])
	var cb [iocbSize]byte
	if err := p.MM.CopyIn(ptr, cb[:]); err != nil {
		return EFAULT
	}
	data, op, fd := le.Uint64(cb[0:]), le.Uint16(cb[16:]), int(int32(le.Uint32(cb[20:])))
	buf, n, off := le.Uint64(cb[24:]), le.Uint64(cb[32:]), int64(le.Uint64(cb[40:]))
	flags, resfd := le.Uint32(cb[56:]), int(int32(le.Uint32(cb[60:])))
	const rwfNowait = 8
	rwFlags := le.Uint32(cb[12:])
	if rwFlags&^(1|2|4|rwfNowait|0x10|0x20) != 0 { // HIPRI, DSYNC, SYNC, NOWAIT, APPEND, NOAPPEND
		return EOPNOTSUPP
	}
	if le.Uint64(cb[48:]) != 0 || int64(n) < 0 { // aio_reserved2, a size above SSIZE_MAX
		return EINVAL
	}
	var notify *eventFD
	if flags&iocbFlagResfd != 0 {
		ef, err := t.getFile(resfd)
		if err != nil {
			return EBADF
		}
		e, ok := ef.Ops.(*eventFD)
		ef.DecRef()
		if !ok {
			return EINVAL
		}
		notify = e
	}
	f, err := t.getIOFile(fd)
	if err != nil {
		return EBADF
	}
	readable, writable := f.Readable(), f.Writable()
	// Pipes, sockets and the like are read and written where they are, as
	// Linux does: the offset is for files that have one.
	st, _ := f.Ops.Stat(f)
	stream := st.Mode&S_IFMT == S_IFIFO || st.Mode&S_IFMT == S_IFSOCK || st.Mode&S_IFMT == S_IFCHR
	var ready uint32 = POLLIN | POLLOUT
	if stream && rwFlags&rwfNowait != 0 {
		ready = f.Ops.Readiness(POLLIN | POLLOUT)
	}
	f.DecRef()
	c.mu.Lock()
	full, dead := len(c.events) >= c.nr, c.dead
	c.mu.Unlock()
	if dead {
		return EINVAL
	}
	if full {
		return EAGAIN
	}
	var res uint64
	switch op {
	case iocbCmdPread, iocbCmdPreadv:
		if !readable {
			return EBADF
		}
		switch {
		case ready&POLLIN == 0:
			res = errno(EAGAIN) // RWF_NOWAIT, and nothing to read
		case op == iocbCmdPread && stream:
			res = t.sysRead(fd, buf, n)
		case op == iocbCmdPread:
			res = t.sysPread(fd, buf, n, off)
		default:
			res = t.sysReadv(fd, buf, int(n), off, !stream)
		}
	case iocbCmdPwrite, iocbCmdPwritev:
		if !writable {
			return EBADF
		}
		switch {
		case ready&POLLOUT == 0:
			res = errno(EAGAIN)
		case op == iocbCmdPwrite && stream:
			res = t.sysWrite(fd, buf, n)
		case op == iocbCmdPwrite:
			res = t.sysPwrite(fd, buf, n, off)
		default:
			res = t.sysWritev(fd, buf, int(n), off, !stream)
		}
	case iocbCmdFsync, iocbCmdFdsync:
		if err := t.sysFsync(fd); err == EINVAL {
			return EINVAL // a file that cannot be synced: refused at once, as Linux does
		} else {
			res = errno(err)
		}
	case iocbCmdPoll:
		p.k.Unsupported("IOCB_CMD_POLL")
		return EINVAL
	default: // IOCB_CMD_NOOP and unknown
		return EINVAL
	}
	if r := int64(res); r == -int64(ERESTARTSYS) || r == -int64(ERESTARTNOINTR) {
		res = errno(EINTR) // the request is not done again: it completes with EINTR
	}
	ev := make([]byte, ioEventSize)
	le.PutUint64(ev[0:], data)
	le.PutUint64(ev[8:], ptr)
	le.PutUint64(ev[16:], res)
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	c.q.Notify()
	if notify != nil {
		notify.mu.Lock()
		notify.count++
		notify.mu.Unlock()
		notify.q.Notify()
	}
	return nil
}

func (t *Thread) sysIoGetevents(id uint64, minNr, nr int64, events, ts, usig uint64) uint64 {
	if minNr < 0 || nr < 0 || minNr > nr {
		return errno(EINVAL)
	}
	c := t.P.aioCtx(id)
	if c == nil {
		return errno(EINVAL)
	}
	timeout, err := t.readTimeout(ts)
	if err != nil {
		return errno(err)
	}
	if usig != 0 { // struct __aio_sigset: the mask and its size
		var b [16]byte
		if err := t.P.MM.CopyIn(usig, b[:]); err != nil {
			return errno(EFAULT)
		}
		if mask := binary.LittleEndian.Uint64(b[0:]); mask != 0 {
			if binary.LittleEndian.Uint64(b[8:]) != 8 {
				return errno(EINVAL)
			}
			if err := t.withSigmask(mask); err != nil {
				return errno(err)
			}
		}
	}
	var got [][]byte
	take := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		k := min(int(nr)-len(got), len(c.events))
		got = append(got, c.events[:k]...)
		c.events = c.events[k:]
		return len(got) >= int(minNr) || len(got) == int(nr) || c.dead
	}
	if !take() {
		ch := make(chan struct{}, 1)
		c.q.Subscribe(ch)
		dl := t.waitUntil(timeout)
		for !take() {
			rem := dl.remaining()
			if rem == 0 {
				break
			}
			if err := t.Block(ch, rem); err == EINTR {
				if len(got) == 0 {
					c.q.Unsubscribe(ch)
					return errno(EINTR)
				}
				break
			}
		}
		c.q.Unsubscribe(ch)
	}
	out := make([]byte, 0, len(got)*ioEventSize)
	for _, ev := range got {
		out = append(out, ev...)
	}
	if err := t.P.MM.CopyOut(events, out); err != nil {
		return errno(EFAULT)
	}
	return uint64(len(got))
}

// anyAIO reports whether a process has an AIO context, which a checkpoint
// does not keep.
func (k *Kernel) anyAIO() bool {
	k.mu.Lock()
	procs := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		procs = append(procs, p)
	}
	k.mu.Unlock()
	for _, p := range procs {
		p.mu.Lock()
		tab := p.aio
		p.mu.Unlock()
		if tab == nil {
			continue
		}
		tab.mu.Lock()
		n := len(tab.ctxs)
		tab.mu.Unlock()
		if n > 0 {
			return true
		}
	}
	return false
}
