package kernel

import (
	"math"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// fallocate(2) modes.
const (
	FALLOC_FL_KEEP_SIZE      = 0x01
	FALLOC_FL_PUNCH_HOLE     = 0x02
	FALLOC_FL_COLLAPSE_RANGE = 0x08
	FALLOC_FL_ZERO_RANGE     = 0x10
	FALLOC_FL_INSERT_RANGE   = 0x20
)

// fallocBlock is the block size that collapsing and inserting ranges need
// offsets and lengths to be multiples of.
const fallocBlock = 4096

// sysFallocate is fallocate(2). File systems here keep no record of which
// blocks are allocated, so a zeroed range is written with zeros, through the
// file's own writes (which keep mappings of the file and inotify up to
// date). A punched hole gives the space back to the host if it can. Collapsing and inserting a range move the data after
// it.
func (t *Thread) sysFallocate(fd, mode int, off, n int64) uint64 {
	f, err := t.getIOFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if off < 0 || n <= 0 {
		return errno(EINVAL)
	}
	const known = FALLOC_FL_KEEP_SIZE | FALLOC_FL_PUNCH_HOLE | FALLOC_FL_COLLAPSE_RANGE | FALLOC_FL_ZERO_RANGE | FALLOC_FL_INSERT_RANGE
	if mode&^known != 0 {
		return errno(EOPNOTSUPP)
	}
	switch {
	case mode&FALLOC_FL_PUNCH_HOLE != 0 && mode&FALLOC_FL_KEEP_SIZE == 0,
		mode&FALLOC_FL_PUNCH_HOLE != 0 && mode&FALLOC_FL_ZERO_RANGE != 0:
		return errno(EOPNOTSUPP)
	case mode&FALLOC_FL_COLLAPSE_RANGE != 0 && mode != FALLOC_FL_COLLAPSE_RANGE,
		mode&FALLOC_FL_INSERT_RANGE != 0 && mode != FALLOC_FL_INSERT_RANGE:
		return errno(EINVAL)
	}
	if !f.Writable() {
		return errno(EBADF)
	}
	ino := f.Inode
	_, isPipe := f.Ops.(*pipeEnd)
	switch {
	case isPipe:
		return errno(ESPIPE) // pipe(2) has no inode, but is a FIFO
	case ino == nil:
		return errno(ENODEV)
	case ino.IsDir():
		return errno(EISDIR)
	case ino.Mode&S_IFMT == S_IFIFO:
		return errno(ESPIPE)
	case !ino.IsReg():
		return errno(ENODEV)
	}
	if off > math.MaxInt64-n {
		return errno(EFBIG)
	}
	if ff, ok := f.Ops.(*fuseFile); ok {
		return t.fuseFallocate(f, ff, mode, off, n)
	}
	end := off + n
	size := ino.Size()
	if seals := ino.Seals.Load(); seals != 0 {
		// As shmem's: no changing the contents under a write seal, no
		// growing under F_SEAL_GROW.
		if mode != 0 && mode != FALLOC_FL_KEEP_SIZE && seals&(F_SEAL_WRITE|F_SEAL_FUTURE_WRITE) != 0 ||
			mode&FALLOC_FL_KEEP_SIZE == 0 && end > size && seals&F_SEAL_GROW != 0 {
			return errno(EPERM)
		}
	}
	t.at = f.at
	switch {
	case mode&FALLOC_FL_PUNCH_HOLE != 0:
		return errno(t.punchHole(f, off, min(end, size)))
	case mode&FALLOC_FL_ZERO_RANGE != 0:
		if mode&FALLOC_FL_KEEP_SIZE != 0 {
			end = min(end, size)
		}
		return errno(t.zeroRange(f, off, end))
	case mode == FALLOC_FL_COLLAPSE_RANGE:
		if off%fallocBlock != 0 || n%fallocBlock != 0 || end >= size {
			return errno(EINVAL)
		}
		if err := t.moveRange(f, end, off, size-end); err != nil {
			return errno(err)
		}
		return t.truncate(ino, size-n)
	case mode == FALLOC_FL_INSERT_RANGE:
		if off%fallocBlock != 0 || n%fallocBlock != 0 || off >= size {
			return errno(EINVAL)
		}
		if size > math.MaxInt64-n {
			return errno(EFBIG)
		}
		if r := t.truncate(ino, size+n); r != 0 {
			return r
		}
		if err := t.moveRange(f, off, end, size-off); err != nil {
			return errno(err)
		}
		return errno(t.zeroRange(f, off, end))
	}
	// Allocate: only the size can show it.
	if mode&FALLOC_FL_KEEP_SIZE == 0 && end > size {
		return t.truncate(ino, end)
	}
	return 0
}

// punchHole makes [off, end) of f a hole in the host's file, or writes zeros
// where that is not possible.
func (t *Thread) punchHole(f *File, off, end int64) error {
	if off >= end {
		return nil
	}
	ino, k := f.Inode, t.P.k
	w, err := ino.Writable()
	if err != nil {
		return err
	}
	if !inMemory(w) {
		defer t.cpu.enter(t.cpu.enter(cpuFile))
	}
	o := k.sharedObject(ino)
	if o != nil {
		o.WriteBack() // not after the zeros
	}
	z, ok := w.(interface{ Zero(off, n int64) error })
	if !ok || z.Zero(off, end-off) != nil {
		return t.zeroRange(f, off, end)
	}
	if o == nil {
		k.M.Mem.ImageInvalidate(ino.Ino, off, end-off)
	} else {
		zeros := make([]byte, min(end-off, 1<<20))
		for at := off; at < end; {
			p := zeros[:min(int64(len(zeros)), end-at)]
			k.fileWritten(ino, p, at)
			at += int64(len(p))
		}
	}
	t.written(ino)
	ino.Mtime = time.Now()
	ino.Ctime = ino.Mtime
	k.fileEvent(ino, f.at, IN_MODIFY)
	return nil
}

// zeroRange writes zeros to [off, end) of f.
func (t *Thread) zeroRange(f *File, off, end int64) error {
	if off >= end {
		return nil
	}
	zero := make([]byte, min(end-off, 1<<16))
	for off < end {
		k := min(int64(len(zero)), end-off)
		w, err := f.Ops.Pwrite(t, f, zero[:k], off)
		if err != nil {
			return err
		}
		if w == 0 {
			return EIO
		}
		off += int64(w)
	}
	return nil
}

// moveRange copies n bytes of f from src to dst, which may overlap.
func (t *Thread) moveRange(f *File, src, dst, n int64) error {
	const chunk = 1 << 16
	buf := make([]byte, min(n, chunk))
	copyAt := func(at, k int64) error {
		r, err := f.Ops.Pread(t, f, buf[:k], src+at)
		if err != nil && r < int(k) {
			return err
		}
		clear(buf[r:k]) // past the end of the file reads as zeros
		_, err = f.Ops.Pwrite(t, f, buf[:k], dst+at)
		return err
	}
	if dst < src {
		for at := int64(0); at < n; at += chunk {
			if err := copyAt(at, min(chunk, n-at)); err != nil {
				return err
			}
		}
		return nil
	}
	for left := n; left > 0; {
		k := min(chunk, left)
		left -= k
		if err := copyAt(left, k); err != nil {
			return err
		}
	}
	return nil
}
