package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
)

// splice, tee and vmsplice. They copy here, so they save the guest the
// system calls and its buffers, not the copying.

const SPLICE_F_NONBLOCK = 2

func pipeOf(f *File) *pipeEnd {
	switch o := f.Ops.(type) {
	case *pipeEnd:
		return o
	case *rdwrFifo:
		return &o.pipeEnd
	}
	return nil
}

// pipeWait waits until a pipe has data to read (write false) or space to
// write. It returns with p.mu held and how much there is: 0 at the end.
func (t *Thread) pipeWait(p *pipe, write, nonblock bool) (int, error) {
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	for {
		p.mu.Lock()
		if write {
			if p.readers == 0 {
				p.mu.Unlock()
				t.signalThread(SigInfo{Signo: SIGPIPE, Code: SI_USER, PID: int32(t.P.PID)})
				return 0, EPIPE
			}
			if n := p.size() - len(p.buf); n > 0 {
				return n, nil
			}
		} else if len(p.buf) > 0 || p.writers == 0 {
			return len(p.buf), nil
		}
		p.mu.Unlock()
		if nonblock {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (t *Thread) sysSplice(infd int, offIn uint64, outfd int, offOut uint64, count uint64, flags int) uint64 {
	if flags&^0xf != 0 {
		return errno(EINVAL)
	}
	in, err := t.getFile(infd)
	if err != nil {
		return errno(err)
	}
	defer in.DecRef()
	out, err := t.getFile(outfd)
	if err != nil {
		return errno(err)
	}
	defer out.DecRef()
	if !in.Readable() || !out.Writable() {
		return errno(EBADF)
	}
	from, to := pipeOf(in), pipeOf(out)
	// The stdin of a process that bacon runs (bacon exec -i, docker exec -i)
	// is a pipe, as fstat says: what pm install -S reads an APK from, by
	// splice into the file of its session.
	hin, _ := in.Ops.(*hostInput)
	switch {
	case from == nil && to == nil && hin == nil, from != nil && to != nil && from.p == to.p:
		return errno(EINVAL)
	case (from != nil || hin != nil) && offIn != 0 || to != nil && offOut != 0:
		return errno(ESPIPE)
	case to == nil && out.Flags()&O_APPEND != 0:
		return errno(EINVAL)
	}
	for _, f := range []*File{in, out} { // what splice works with on Linux, too
		if pipeOf(f) != nil || f == in && hin != nil {
			continue
		}
		switch o := f.Ops.(type) {
		case *socket:
			if o.typ != SOCK_STREAM {
				return errno(EINVAL)
			}
		case *regFile, *genFile, devFile, *fuseFile:
		default:
			return errno(EINVAL)
		}
	}
	if count == 0 {
		return 0
	}
	if hin != nil && to == nil {
		return t.spliceHostInput(hin, in, out, offOut, count)
	}
	offset := func(addr uint64) (int64, error) {
		var b [8]byte
		if t.P.MM.CopyIn(addr, b[:]) != nil {
			return 0, EFAULT
		}
		off := int64(binary.LittleEndian.Uint64(b[:]))
		if off < 0 {
			return 0, EINVAL
		}
		return off, nil
	}
	advance := func(addr uint64, off int64) {
		t.P.MM.CopyOut(addr, binary.LittleEndian.AppendUint64(nil, uint64(off)))
	}
	nonblock := flags&SPLICE_F_NONBLOCK != 0
	if from == nil {
		room, err := t.pipeWait(to.p, true, nonblock || out.NonBlock())
		if err != nil {
			return errno(err)
		}
		to.p.mu.Unlock()
		b := make([]byte, min(count, uint64(room)))
		var n int
		if offIn != 0 {
			off, err := offset(offIn)
			if err != nil {
				return errno(err)
			}
			if n, err = in.Ops.Pread(t, in, b, off); err != nil {
				return errno(err)
			}
			advance(offIn, off+int64(n))
		} else if fd := fuseDevOf(in); fd != nil {
			if n, err = fd.read(t, in, b, int(min(count, 1<<30))); err != nil {
				return errno(err)
			}
		} else if s, ok := in.Ops.(*socket); ok && nonblock {
			// Linux passes SPLICE_F_NONBLOCK on to the socket, as
			// MSG_DONTWAIT.
			r, err := t.sockRecv(s, in, b, MSG_DONTWAIT)
			dropRights(r.anc)
			if err != nil {
				return errno(err)
			}
			n = r.n
		} else if n, err = in.Ops.Read(t, in, b); err != nil {
			return errno(err)
		}
		if n == 0 {
			return 0
		}
		// Without waiting: there was room, and what is read already cannot
		// go back.
		to.p.mu.Lock()
		to.p.buf = append(to.p.buf, b[:n]...)
		to.p.mu.Unlock()
		to.p.q.Notify()
		return uint64(n)
	}
	room := int(min(count, uint64(from.p.size())))
	if to != nil {
		n, err := t.pipeWait(to.p, true, nonblock || out.NonBlock())
		if err != nil {
			return errno(err)
		}
		to.p.mu.Unlock()
		room = min(room, n)
	}
	var off int64
	if offOut != 0 {
		if off, err = offset(offOut); err != nil {
			return errno(err)
		}
	}
	n, err := t.pipeWait(from.p, false, nonblock || in.NonBlock())
	if err != nil {
		return errno(err)
	}
	b := append([]byte(nil), from.p.buf[:min(n, room)]...)
	from.p.take(len(b))
	from.p.mu.Unlock()
	if len(b) == 0 {
		return 0
	}
	switch {
	case to != nil:
		to.p.mu.Lock()
		to.p.buf = append(to.p.buf, b...)
		to.p.mu.Unlock()
		to.p.q.Notify()
		n = len(b)
	case offOut != 0:
		n, err = out.Ops.Pwrite(t, out, b, off)
		advance(offOut, off+int64(n))
	default:
		n, err = out.Ops.Write(t, out, b)
	}
	if n < len(b) { // the rest stays in the pipe
		from.p.mu.Lock()
		from.p.buf = append(b[n:len(b):len(b)], from.p.buf...)
		from.p.mu.Unlock()
	}
	from.p.q.Notify()
	if n == 0 && err != nil {
		return errno(err)
	}
	return uint64(n)
}

// take removes n bytes from the front, with p.mu held.
func (p *pipe) take(n int) {
	if p.buf = p.buf[n:]; len(p.buf) == 0 {
		p.buf = nil
	}
}

func (t *Thread) sysTee(infd, outfd int, count uint64, flags int) uint64 {
	in, err := t.getFile(infd)
	if err != nil {
		return errno(err)
	}
	defer in.DecRef()
	out, err := t.getFile(outfd)
	if err != nil {
		return errno(err)
	}
	defer out.DecRef()
	if !in.Readable() || !out.Writable() {
		return errno(EBADF)
	}
	from, to := pipeOf(in), pipeOf(out)
	if flags&^0xf != 0 || from == nil || to == nil || from.p == to.p {
		return errno(EINVAL)
	}
	if count == 0 {
		return 0
	}
	nonblock := flags&SPLICE_F_NONBLOCK != 0
	if _, err := t.pipeWait(from.p, false, nonblock || in.NonBlock()); err != nil {
		return errno(err)
	}
	from.p.mu.Unlock()
	room, err := t.pipeWait(to.p, true, nonblock || out.NonBlock())
	if err != nil {
		return errno(err)
	}
	to.p.mu.Unlock()
	from.p.mu.Lock()
	b := append([]byte(nil), from.p.buf[:min(uint64(len(from.p.buf)), uint64(room), count)]...)
	from.p.mu.Unlock()
	to.p.mu.Lock()
	to.p.buf = append(to.p.buf, b...)
	to.p.mu.Unlock()
	to.p.q.Notify()
	return uint64(len(b))
}

func (t *Thread) sysVmsplice(fd int, iov uint64, cnt, flags int) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	e := pipeOf(f)
	if e == nil || flags&^0xf != 0 {
		f.DecRef()
		if e == nil {
			return errno(EBADF)
		}
		return errno(EINVAL)
	}
	write := e.write || f.Writable()
	if flags&SPLICE_F_NONBLOCK != 0 {
		n, err := t.pipeWait(e.p, write, true)
		if err != nil {
			f.DecRef()
			return errno(err)
		}
		e.p.mu.Unlock()
		if write && n < 4096 {
			f.DecRef()
			return errno(EAGAIN)
		}
	}
	f.DecRef()
	if write {
		return t.sysWritev(fd, iov, cnt, 0, false)
	}
	return t.sysReadv(fd, iov, cnt, 0, false)
}

// spliceHostInput is splice from a host's stdin (hostInput) into a file
// that is no pipe: what is read and not written goes back to the front of
// the input, as it would stay in a pipe.
func (t *Thread) spliceHostInput(h *hostInput, in, out *File, offOut, count uint64) uint64 {
	b := make([]byte, min(count, 1<<16))
	n, err := h.Read(t, in, b)
	if err != nil {
		return errno(err)
	}
	if n == 0 {
		return 0
	}
	b = b[:n]
	var w int
	if offOut != 0 {
		var ob [8]byte
		if t.P.MM.CopyIn(offOut, ob[:]) != nil {
			err = EFAULT
		} else if off := int64(binary.LittleEndian.Uint64(ob[:])); off < 0 {
			err = EINVAL
		} else if w, err = out.Ops.Pwrite(t, out, b, off); w > 0 {
			t.P.MM.CopyOut(offOut, binary.LittleEndian.AppendUint64(nil, uint64(off+int64(w))))
		}
	} else {
		w, err = out.Ops.Write(t, out, b)
	}
	if w < len(b) {
		h.mu.Lock()
		h.buf = append(b[w:len(b):len(b)], h.buf...)
		h.mu.Unlock()
		h.q.Notify()
	}
	if w == 0 && err != nil {
		return errno(err)
	}
	return uint64(w)
}
