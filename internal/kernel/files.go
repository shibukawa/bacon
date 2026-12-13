package kernel

import (
	"crypto/rand"
	"encoding/binary"
	"io"
	"sync"
	"time"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vfs"
)

func timeNs(t time.Time) int64 { return t.UnixNano() }

func inodeStat(n *vfs.Inode) Stat {
	var dev uint64 = 0x800
	if n.FS != nil {
		dev = n.FS.Dev
	}
	size := n.Size()
	return Stat{
		Dev: dev, Ino: n.Ino, Mode: n.Mode, Nlink: n.Nlink, UID: n.UID, GID: n.GID,
		Rdev: n.Rdev, Size: size, Blksize: 4096, Blocks: (size + 511) / 512,
		Atime: timeNs(n.Atime), Mtime: timeNs(n.Mtime), Ctime: timeNs(n.Ctime),
	}
}

// ---- regular files ----

type regFile struct {
	fileBase
	ino     *vfs.Inode
	release func() // closes the host file; may be nil
}

func (r *regFile) Release() {
	if r.release != nil {
		r.release()
	}
}

func (r *regFile) data(write bool) (vfs.Data, vfs.WritableData, error) {
	if write {
		w, err := r.ino.Writable()
		return w, w, err
	}
	return r.ino.Data, nil, nil
}

func (r *regFile) Read(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := r.Pread(t, f, p, f.Off)
	f.Off += int64(n)
	return n, err
}

func (r *regFile) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, EINVAL
	}
	if !inMemory(r.ino.Data) {
		defer t.cpu.enter(t.cpu.enter(cpuFile))
	}
	if o := t.P.k.sharedObject(r.ino); o != nil {
		o.WriteBack() // make mmap writes visible to read(2)
	}
	n, err := r.ino.Data.ReadAt(p, off)
	if err != nil && err != io.EOF && n == 0 {
		if e, ok := err.(Errno); ok {
			return 0, e
		}
		return 0, EIO
	}
	if n > 0 {
		if !inMemory(r.ino.Data) {
			t.P.fileRead(n)
		}
		t.P.k.fileEvent(r.ino, f.at, IN_ACCESS)
	}
	return n, nil
}

func (r *regFile) Write(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Flags()&O_APPEND != 0 {
		f.Off = r.ino.Size()
	}
	n, err := r.Pwrite(t, f, p, f.Off)
	f.Off += int64(n)
	return n, err
}

func (r *regFile) Pwrite(t *Thread, f *File, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, EINVAL
	}
	_, w, err := r.data(true)
	if err != nil {
		return 0, err
	}
	if !inMemory(w) {
		defer t.cpu.enter(t.cpu.enter(cpuFile))
	}
	n, err := w.WriteAt(p, off)
	t.P.k.fileWritten(r.ino, p[:n], off)
	t.written(r.ino)
	if n > 0 && !inMemory(w) {
		t.P.fileWrote(n)
	}
	if err != nil {
		return n, EIO
	}
	r.ino.Mtime = time.Now()
	r.ino.Ctime = r.ino.Mtime
	if n > 0 {
		t.P.k.fileEvent(r.ino, f.at, IN_MODIFY)
	}
	if f.Flags()&O_DSYNC != 0 { // also set in O_SYNC
		if err := r.ino.Sync(); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (r *regFile) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return seekCommon(&f.Off, r.ino.Size(), off, whence)
}

func seekCommon(cur *int64, size, off int64, whence int) (int64, error) {
	var n int64
	switch whence {
	case 0:
		n = off
	case 1:
		n = *cur + off
	case 2:
		n = size + off
	case 3: // SEEK_DATA
		if off >= size {
			return 0, ENXIO
		}
		n = off
	case 4: // SEEK_HOLE
		if off >= size {
			return 0, ENXIO
		}
		n = size
	default:
		return 0, EINVAL
	}
	if n < 0 {
		return 0, EINVAL
	}
	*cur = n
	return n, nil
}

func (r *regFile) Stat(f *File) (Stat, error) { return inodeStat(r.ino), nil }

func (r *regFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	const FIONREAD = 0x541B
	if cmd == FIONREAD {
		f.mu.Lock()
		n := r.ino.Size() - f.Off
		f.mu.Unlock()
		if n < 0 {
			n = 0
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return 0, t.P.MM.CopyOut(arg, b[:])
	}
	return 0, ENOTTY
}

// ---- generated (procfs) files: content snapshot at open ----

type genFile struct {
	fileBase
	ino  *vfs.Inode
	mu   sync.Mutex
	data []byte
	read bool // data has been read from its start
}

func (g *genFile) Read(t *Thread, f *File, p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, _ := g.Pread(t, f, p, f.Off)
	f.Off += int64(n)
	return n, nil
}

func (g *genFile) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if off == 0 {
		// Reading from the start again gives the current contents; top and
		// others keep their files open.
		if g.read && g.ino != nil && g.ino.Gen != nil {
			g.data = g.ino.Gen()
		}
		g.read = true
	}
	if off >= int64(len(g.data)) {
		return 0, nil
	}
	return copy(p, g.data[off:]), nil
}

func (g *genFile) Write(t *Thread, f *File, p []byte) (int, error) {
	return len(p), nil // writes to /proc/sys etc are accepted and ignored
}

func (g *genFile) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g.mu.Lock()
	size := int64(len(g.data))
	g.mu.Unlock()
	return seekCommon(&f.Off, size, off, whence)
}

func (g *genFile) Stat(f *File) (Stat, error) { return inodeStat(g.ino), nil }

// ---- directories ----

type dirFile struct {
	fileBase
	ino *vfs.Inode
}

func (d *dirFile) Read(*Thread, *File, []byte) (int, error) { return 0, EISDIR }
func (d *dirFile) Write(*Thread, *File, []byte) (int, error) {
	return 0, EISDIR
}
func (d *dirFile) Stat(f *File) (Stat, error) { return inodeStat(d.ino), nil }
func (d *dirFile) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if whence != 0 || off < 0 {
		return 0, EINVAL
	}
	f.Off = off
	if off == 0 {
		f.dirNames = nil
	}
	return off, nil
}

// ---- simple character devices ----

type devNull struct{ fileBase }

func (devNull) Read(*Thread, *File, []byte) (int, error)         { return 0, nil }
func (devNull) Write(_ *Thread, _ *File, p []byte) (int, error)  { return len(p), nil }
func (devNull) Pread(*Thread, *File, []byte, int64) (int, error) { return 0, nil }
func (devNull) Pwrite(_ *Thread, _ *File, p []byte, _ int64) (int, error) {
	return len(p), nil
}
func (devNull) Seek(*File, int64, int) (int64, error) { return 0, nil }

type devZero struct{ fileBase }

func (devZero) Read(_ *Thread, _ *File, p []byte) (int, error) { clear(p); return len(p), nil }
func (devZero) Write(_ *Thread, _ *File, p []byte) (int, error) {
	return len(p), nil
}
func (devZero) Pread(_ *Thread, _ *File, p []byte, _ int64) (int, error) {
	clear(p)
	return len(p), nil
}
func (devZero) Seek(*File, int64, int) (int64, error) { return 0, nil }

type devFull struct{ devZero }

func (devFull) Write(*Thread, *File, []byte) (int, error) { return 0, ENOSPC }

type devRandom struct{ fileBase }

func (devRandom) Read(_ *Thread, _ *File, p []byte) (int, error) {
	rand.Read(p)
	return len(p), nil
}
func (devRandom) Write(_ *Thread, _ *File, p []byte) (int, error) { return len(p), nil }
func (devRandom) Seek(*File, int64, int) (int64, error)           { return 0, nil }

// devStat wraps a device to report the inode's stat.
type devFile struct {
	FileOps
	ino *vfs.Inode
}

func (d devFile) Stat(f *File) (Stat, error) {
	if d.ino == nil {
		return d.FileOps.Stat(f)
	}
	return inodeStat(d.ino), nil
}

// Mmap forwards to devices that can be mapped. It returns the object to map
// and the offset of the mapping in it.
func (d devFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	if m, ok := d.FileOps.(mappable); ok {
		return m.Mmap(off, length)
	}
	return nil, 0, ENODEV
}

type mappable interface {
	Mmap(off, length uint64) (*mm.SharedObject, uint64, error)
}

func mkdev(major, minor uint32) uint64 {
	return uint64(minor&0xff) | uint64(major&0xfff)<<8 | uint64(minor&^0xff)<<12
}

func devMajorMinor(rdev uint64) (uint32, uint32) {
	return uint32(rdev>>8&0xfff | rdev>>32&^0xfff), uint32(rdev&0xff | rdev>>12&^0xff)
}

// ---- pipes ----

const pipeBuf = 64 << 10

type pipe struct {
	mu      sync.Mutex
	buf     []byte
	readers int
	writers int
	q       WaitQueue
	id      uint64
}

var pipeIDs struct {
	sync.Mutex
	n uint64
}

func newPipe() *pipe {
	pipeIDs.Lock()
	pipeIDs.n++
	id := pipeIDs.n
	pipeIDs.Unlock()
	return &pipe{id: id + 10000}
}

type pipeEnd struct {
	fileBase
	p     *pipe
	write bool
	ino   *vfs.Inode
}

func (e *pipeEnd) Queue() *WaitQueue { return &e.p.q }

func (e *pipeEnd) Readiness(mask uint32) uint32 {
	p := e.p
	p.mu.Lock()
	defer p.mu.Unlock()
	var r uint32
	if e.write {
		if p.readers == 0 {
			r |= POLLERR
		} else if len(p.buf) < pipeBuf {
			r |= POLLOUT | POLLWRNORM
		}
	} else {
		if len(p.buf) > 0 {
			r |= POLLIN | POLLRDNORM
		}
		if p.writers == 0 {
			r |= POLLHUP
		}
	}
	return r & (mask | POLLERR | POLLHUP)
}

func (e *pipeEnd) Read(t *Thread, f *File, b []byte) (int, error) {
	if e.write {
		return 0, EBADF
	}
	p := e.p
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	for {
		p.mu.Lock()
		if len(p.buf) > 0 {
			n := copy(b, p.buf)
			p.buf = p.buf[n:]
			if len(p.buf) == 0 {
				p.buf = nil
			}
			p.mu.Unlock()
			p.q.Notify()
			return n, nil
		}
		if p.writers == 0 {
			p.mu.Unlock()
			return 0, nil
		}
		p.mu.Unlock()
		if f.NonBlock() {
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (e *pipeEnd) Write(t *Thread, f *File, b []byte) (int, error) {
	if !e.write {
		return 0, EBADF
	}
	p := e.p
	ch := make(chan struct{}, 1)
	p.q.Subscribe(ch)
	defer p.q.Unsubscribe(ch)
	written := 0
	for written < len(b) {
		p.mu.Lock()
		if p.readers == 0 {
			p.mu.Unlock()
			t.signalThread(SigInfo{Signo: SIGPIPE, Code: SI_USER, PID: int32(t.P.PID)})
			if written > 0 {
				return written, nil
			}
			return 0, EPIPE
		}
		space := pipeBuf - len(p.buf)
		// Writes <= PIPE_BUF are atomic.
		if space > 0 && (len(b)-written > 4096 || space >= len(b)-written) {
			n := min(space, len(b)-written)
			p.buf = append(p.buf, b[written:written+n]...)
			written += n
			p.mu.Unlock()
			p.q.Notify()
			continue
		}
		p.mu.Unlock()
		if f.NonBlock() {
			if written > 0 {
				return written, nil
			}
			return 0, EAGAIN
		}
		if err := t.Block(ch, -1); err == EINTR {
			if written > 0 {
				return written, nil
			}
			return 0, ERESTARTSYS
		}
	}
	return written, nil
}

func (e *pipeEnd) Stat(f *File) (Stat, error) {
	if e.ino != nil {
		return inodeStat(e.ino), nil
	}
	return Stat{Dev: 0xC, Ino: e.p.id, Mode: S_IFIFO | 0o600, Nlink: 1, Blksize: 4096}, nil
}

func (e *pipeEnd) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	const FIONREAD = 0x541B
	if cmd == FIONREAD {
		e.p.mu.Lock()
		n := len(e.p.buf)
		e.p.mu.Unlock()
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return 0, t.P.MM.CopyOut(arg, b[:])
	}
	return 0, ENOTTY
}

func (e *pipeEnd) Release() {
	p := e.p
	p.mu.Lock()
	if e.write {
		p.writers--
	} else {
		p.readers--
	}
	p.mu.Unlock()
	p.q.Notify()
}

func newPipeFiles() (*File, *File) {
	p := newPipe()
	p.readers, p.writers = 1, 1
	r := NewFile(&pipeEnd{p: p}, nil, O_RDONLY, "pipe:["+itoa(int(p.id))+"]")
	w := NewFile(&pipeEnd{p: p, write: true}, nil, O_WRONLY, "pipe:["+itoa(int(p.id))+"]")
	return r, w
}

// openFifo opens a named pipe.
func openFifo(t *Thread, ino *vfs.Inode, flags int, path string) (*File, error) {
	k := t.P.k
	k.mu.Lock()
	p, _ := ino.Pipe.(*pipe)
	if p == nil {
		p = newPipe()
		ino.Pipe = p
	}
	k.mu.Unlock()
	acc := flags & O_ACCMODE
	p.mu.Lock()
	switch acc {
	case O_RDONLY:
		p.readers++
	case O_WRONLY:
		p.writers++
	default:
		p.readers++
		p.writers++
	}
	p.mu.Unlock()
	p.q.Notify()
	// Block until the other side opens (unless nonblocking or O_RDWR).
	if acc != O_RDWR && flags&O_NONBLOCK == 0 {
		ch := make(chan struct{}, 1)
		p.q.Subscribe(ch)
		defer p.q.Unsubscribe(ch)
		for {
			p.mu.Lock()
			ok := (acc == O_RDONLY && p.writers > 0) || (acc == O_WRONLY && p.readers > 0)
			p.mu.Unlock()
			if ok {
				break
			}
			if err := t.Block(ch, -1); err == EINTR {
				p.mu.Lock()
				if acc == O_RDONLY {
					p.readers--
				} else {
					p.writers--
				}
				p.mu.Unlock()
				return nil, ERESTARTSYS
			}
		}
	} else if acc == O_WRONLY && flags&O_NONBLOCK != 0 {
		p.mu.Lock()
		if p.readers == 0 {
			p.writers--
			p.mu.Unlock()
			return nil, ENXIO
		}
		p.mu.Unlock()
	}
	if acc == O_RDWR {
		// Model O_RDWR as a reader end that also holds a writer reference.
		return NewFile(&rdwrFifo{pipeEnd{p: p, ino: ino}}, ino, flags, path), nil
	}
	return NewFile(&pipeEnd{p: p, write: acc == O_WRONLY, ino: ino}, ino, flags, path), nil
}

type rdwrFifo struct{ pipeEnd }

func (r *rdwrFifo) Write(t *Thread, f *File, b []byte) (int, error) {
	w := pipeEnd{p: r.p, write: true}
	return w.Write(t, f, b)
}

func (r *rdwrFifo) Release() {
	r.p.mu.Lock()
	r.p.readers--
	r.p.writers--
	r.p.mu.Unlock()
	r.p.q.Notify()
}
