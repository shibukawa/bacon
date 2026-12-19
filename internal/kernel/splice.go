package kernel

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
)

// splice(2), tee(2) and vmsplice(2). The pipe side works on the buffer of
// the pipe directly; the other side is read or written like by read and
// write (or pread and pwrite with an offset), so files, sockets and
// terminals behave as they do there. Nothing is shared by reference: the
// data is copied, which the programs cannot tell.

// splice flags.
const (
	SPLICE_F_MOVE     = 1
	SPLICE_F_NONBLOCK = 2
	SPLICE_F_MORE     = 4
	SPLICE_F_GIFT     = 8
)

// pipeOf returns the pipe that f is an end of, or nil.
func pipeOf(f *File) *pipe {
	switch e := f.Ops.(type) {
	case *pipeEnd:
		return e.p
	case *rdwrFifo:
		return e.p
	}
	return nil
}

// waitData waits until p has data. It returns with p.mu held and true, or
// with it released: false and nil at the end (no writers), or an error.
func (t *Thread) waitData(p *pipe, nonblock bool, ch chan struct{}) (bool, error) {
	for {
		p.mu.Lock()
		if len(p.buf) > 0 {
			return true, nil
		}
		w := p.writers
		p.mu.Unlock()
		if w == 0 {
			return false, nil
		}
		if nonblock {
			return false, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return false, ERESTARTSYS
		}
	}
}

// waitSpace waits until p has room and returns how much, with p.mu
// released.
func (t *Thread) waitSpace(p *pipe, nonblock bool, ch chan struct{}) (int, error) {
	for {
		p.mu.Lock()
		if p.readers == 0 {
			p.mu.Unlock()
			t.signalThread(SigInfo{Signo: SIGPIPE, Code: SI_USER, PID: int32(t.P.PID)})
			return 0, EPIPE
		}
		space := pipeBuf - len(p.buf)
		p.mu.Unlock()
		if space > 0 {
			return space, nil
		}
		if nonblock {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

// take removes up to n bytes from the front of p's buffer, with p.mu held,
// and releases it.
func (p *pipe) take(n int) []byte {
	n = min(n, len(p.buf))
	b := append([]byte(nil), p.buf[:n]...)
	p.buf = p.buf[n:]
	if len(p.buf) == 0 {
		p.buf = nil
	}
	p.mu.Unlock()
	p.q.Notify()
	return b
}

// putBack returns bytes that could not be passed on to the front of p's
// buffer.
func (p *pipe) putBack(b []byte) {
	if len(b) == 0 {
		return
	}
	p.mu.Lock()
	p.buf = append(append([]byte(nil), b...), p.buf...)
	p.mu.Unlock()
	p.q.Notify()
}

// put appends b to p's buffer for t.
func (t *Thread) put(p *pipe, b []byte) {
	if len(b) == 0 {
		return
	}
	p.mu.Lock()
	p.buf = append(p.buf, b...)
	p.wrote(t)
	p.mu.Unlock()
	t.stream(p)
	p.q.Notify()
}

// spliceOff reads the offset that offp points to; -1 without one.
func (t *Thread) spliceOff(offp uint64) (int64, error) {
	if offp == 0 {
		return -1, nil
	}
	var b [8]byte
	if err := t.P.MM.CopyIn(offp, b[:]); err != nil {
		return 0, EFAULT
	}
	off := int64(binary.LittleEndian.Uint64(b[:]))
	if off < 0 {
		return 0, EINVAL
	}
	return off, nil
}

func (t *Thread) sysSplice(infd int, offIn uint64, outfd int, offOut uint64, length uint64, flags int) uint64 {
	if flags&^(SPLICE_F_MOVE|SPLICE_F_NONBLOCK|SPLICE_F_MORE|SPLICE_F_GIFT) != 0 {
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
	if !in.Readable() || !out.Writable() || in.Flags()&O_PATH != 0 || out.Flags()&O_PATH != 0 {
		return errno(EBADF)
	}
	ip, op := pipeOf(in), pipeOf(out)
	if ip == nil && op == nil {
		return errno(EINVAL)
	}
	if ip != nil && offIn != 0 || op != nil && offOut != 0 {
		return errno(ESPIPE)
	}
	if ip != nil && ip == op {
		return errno(EINVAL)
	}
	if op == nil && out.Flags()&O_APPEND != 0 {
		return errno(EINVAL)
	}
	if length == 0 {
		return 0
	}
	n := int(min(length, maxIO))
	nonblock := flags&SPLICE_F_NONBLOCK != 0
	switch {
	case ip != nil && op != nil:
		return errno2n(t.splicePipes(ip, op, n, nonblock || in.NonBlock() || out.NonBlock(), false))
	case ip != nil:
		off, err := t.spliceOff(offOut)
		if err != nil {
			return errno(err)
		}
		r, err := t.spliceFromPipe(ip, out, off, n, nonblock || in.NonBlock())
		if r > 0 && off >= 0 {
			t.putOff(offOut, off+int64(r))
		}
		return errno2n(r, err)
	default:
		off, err := t.spliceOff(offIn)
		if err != nil {
			return errno(err)
		}
		r, err := t.spliceToPipe(in, off, op, n, nonblock || out.NonBlock(), nonblock)
		if r > 0 && off >= 0 {
			t.putOff(offIn, off+int64(r))
		}
		return errno2n(r, err)
	}
}

func (t *Thread) putOff(offp uint64, off int64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(off))
	t.P.MM.CopyOut(offp, b[:])
}

// errno2n returns n, or the error if nothing was done.
func errno2n(n int, err error) uint64 {
	if n == 0 && err != nil {
		return errno(err)
	}
	return uint64(n)
}

// spliceFromPipe moves up to n bytes from p to the file out, at off unless
// it is -1.
func (t *Thread) spliceFromPipe(p *pipe, out *File, off int64, n int, nonblock bool) (int, error) {
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	ok, err := t.waitData(p, nonblock, ch)
	if !ok {
		return 0, err
	}
	b := p.take(n)
	var w int
	if off >= 0 {
		w, err = out.Ops.Pwrite(t, out, b, off)
	} else {
		w, err = out.Ops.Write(t, out, b)
	}
	w = max(w, 0)
	p.putBack(b[w:])
	return w, err
}

// spliceToPipe moves up to n bytes from the file in, at off unless it is
// -1, to p. dontwait (SPLICE_F_NONBLOCK) makes a socket's read not block
// either, as MSG_DONTWAIT does: Linux passes it on to the socket.
func (t *Thread) spliceToPipe(in *File, off int64, p *pipe, n int, nonblock, dontwait bool) (int, error) {
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	space, err := t.waitSpace(p, nonblock, ch)
	if err != nil {
		return 0, err
	}
	b := make([]byte, min(n, space))
	var r int
	if s, ok := in.Ops.(*socket); ok && dontwait {
		var anc []rights
		r, _, anc, _, err = t.sockRecv(s, in, b, MSG_DONTWAIT)
		dropRights(anc)
	} else if off >= 0 {
		r, err = in.Ops.Pread(t, in, b, off)
	} else {
		r, err = in.Ops.Read(t, in, b)
	}
	r = max(r, 0)
	t.put(p, b[:r])
	return r, err
}

// splicePipes moves (or with keep, copies: tee) up to n bytes from the pipe
// in to the pipe out.
func (t *Thread) splicePipes(in, out *pipe, n int, nonblock, keep bool) (int, error) {
	ch := make(chan struct{}, 1)
	in.q.Subscribe(ch)
	defer in.q.Unsubscribe(ch)
	out.q.Subscribe(ch)
	defer out.q.Unsubscribe(ch)
	for {
		ok, err := t.waitData(in, nonblock, ch)
		if !ok {
			return 0, err
		}
		in.mu.Unlock()
		space, err := t.waitSpace(out, nonblock, ch)
		if err != nil {
			return 0, err
		}
		in.mu.Lock()
		if len(in.buf) == 0 {
			in.mu.Unlock() // another reader was faster
			continue
		}
		k := min(n, space)
		var b []byte
		if keep {
			b = append([]byte(nil), in.buf[:min(k, len(in.buf))]...)
			in.mu.Unlock()
		} else {
			b = in.take(k)
		}
		t.put(out, b)
		return len(b), nil
	}
}

func (t *Thread) sysTee(infd, outfd int, length uint64, flags int) uint64 {
	if flags&^(SPLICE_F_MOVE|SPLICE_F_NONBLOCK|SPLICE_F_MORE|SPLICE_F_GIFT) != 0 {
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
	ip, op := pipeOf(in), pipeOf(out)
	if ip == nil || op == nil || ip == op {
		return errno(EINVAL)
	}
	if length == 0 {
		return 0
	}
	nonblock := flags&SPLICE_F_NONBLOCK != 0 || in.NonBlock() || out.NonBlock()
	return errno2n(t.splicePipes(ip, op, int(min(length, maxIO)), nonblock, true))
}

func (t *Thread) sysVmsplice(fd int, iov uint64, cnt int, flags int) uint64 {
	if flags&^(SPLICE_F_MOVE|SPLICE_F_NONBLOCK|SPLICE_F_MORE|SPLICE_F_GIFT) != 0 {
		return errno(EINVAL)
	}
	vec, err := t.readIovec(iov, cnt)
	if err != nil {
		return errno(err)
	}
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	p := pipeOf(f)
	if p == nil {
		return errno(EBADF)
	}
	var total uint64
	for _, v := range vec {
		total += v[1]
	}
	total = min(total, maxIO)
	if total == 0 {
		return 0
	}
	nonblock := flags&SPLICE_F_NONBLOCK != 0 || f.NonBlock()
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	switch {
	case f.Writable():
		// User memory into the pipe, as much as fits.
		space, err := t.waitSpace(p, nonblock, ch)
		if err != nil {
			return errno(err)
		}
		b := make([]byte, 0, min(total, uint64(space)))
		for _, v := range vec {
			k := min(v[1], uint64(cap(b)-len(b)))
			if k == 0 {
				continue
			}
			c := make([]byte, k)
			if err := t.P.MM.CopyIn(v[0], c); err != nil {
				if len(b) == 0 {
					return errno(EFAULT)
				}
				break
			}
			b = append(b, c...)
		}
		t.put(p, b)
		return uint64(len(b))
	case f.Readable():
		// The pipe into user memory.
		ok, err := t.waitData(p, nonblock, ch)
		if !ok {
			return errno2n(0, err)
		}
		b := p.take(int(total))
		done := 0
		for _, v := range vec {
			k := min(int(v[1]), len(b)-done)
			if k == 0 {
				continue
			}
			if err := t.P.MM.CopyOut(v[0], b[done:done+k]); err != nil {
				p.putBack(b[done:])
				if done == 0 {
					return errno(EFAULT)
				}
				return uint64(done)
			}
			done += k
		}
		return uint64(done)
	}
	return errno(EBADF)
}
