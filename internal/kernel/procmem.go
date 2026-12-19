package kernel

import (
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

// memNode is /proc/PID/mem.
func (p *Process) memNode() *vfs.Inode {
	n := vfs.NewInode(procFS, S_IFREG|0o600)
	n.Dev = procMem{p, n}
	return n
}

type procMem struct {
	p *Process
	n *vfs.Inode
}

func (d procMem) Open(flags int) (any, error) { return &memFile{ino: d.n, mem: d.p.MM}, nil }

// memFile is the memory that a process had when the file was opened.
type memFile struct {
	fileBase
	ino *vfs.Inode
	mem *mm.AddressSpace
}

func (m *memFile) Pread(t *Thread, f *File, b []byte, off int64) (int, error) {
	return m.move(b, off, func(va uint64, b []byte) error { return m.mem.Peek(va, b) })
}

func (m *memFile) Pwrite(t *Thread, f *File, b []byte, off int64) (int, error) {
	return m.move(b, off, func(va uint64, b []byte) error { return t.patch(m.mem, va, b) })
}

// move goes page by page, up to one that is not there.
func (m *memFile) move(b []byte, off int64, f func(va uint64, b []byte) error) (n int, err error) {
	if m.mem == nil || m.mem.Released() {
		return 0, nil
	}
	for n < len(b) {
		va := uint64(off) + uint64(n)
		k := min(len(b)-n, int(mm.PageSize-va%mm.PageSize))
		if f(va, b[n:n+k]) != nil {
			if n == 0 {
				return 0, EIO
			}
			break
		}
		n += k
	}
	return n, nil
}

func (m *memFile) Read(t *Thread, f *File, b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := m.Pread(t, f, b, f.Off)
	f.Off += int64(n)
	return n, err
}

func (m *memFile) Write(t *Thread, f *File, b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := m.Pwrite(t, f, b, f.Off)
	f.Off += int64(n)
	return n, err
}

func (m *memFile) Seek(f *File, off int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch whence {
	case 0:
	case 1:
		off += f.Off
	default:
		return 0, EINVAL
	}
	f.Off = off
	return off, nil
}

func (m *memFile) Stat(f *File) (Stat, error) { return inodeStat(m.ino), nil }
