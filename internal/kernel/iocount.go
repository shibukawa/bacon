package kernel

import (
	"fmt"
	"sync/atomic"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

// ioCount counts the I/O of a process or of the container.
//
// calls count what read and write calls of all kinds transferred, whatever
// the file is. files count what was read from and written to files of the
// host, by calls, mappings and page faults. Files in memory are not included,
// nor are pages that were in bacon's page cache. Windows' cache may have had the
// data, so this is not what the disk did.
type ioCount struct {
	callsRead, callsWrite ioDir
	filesRead, filesWrite ioDir
	faults                atomic.Int64 // ns for reading files in page faults; only of the container
}

type ioDir struct{ bytes, count atomic.Uint64 }

func (d *ioDir) add(n int) {
	d.bytes.Add(uint64(n))
	d.count.Add(1)
}

func inMemory(d vfs.Data) bool {
	_, ok := d.(*vfs.MemData)
	return ok
}

func (p *Process) fileRead(n int)  { p.io.filesRead.add(n); p.k.io.filesRead.add(n) }
func (p *Process) fileWrote(n int) { p.io.filesWrite.add(n); p.k.io.filesWrite.add(n) }

// setMM gives the process its own address space.
func (p *Process) setMM(as *mm.AddressSpace) {
	as.SetReadHook(func(n int, d time.Duration) {
		p.fileRead(n)
		p.k.io.faults.Add(int64(d))
	})
	p.MM = as
}

// InMemory tells the address space that reading a page is no file I/O.
func (r fileReader) InMemory() bool  { return inMemory(r.ino.Contents()) }
func (r inodeReader) InMemory() bool { return inMemory(r.ino.Contents()) }

// countCall accounts for a system call that returned ret.
func (p *Process) countCall(nr, ret uint64) {
	if int64(ret) < 0 {
		return
	}
	switch nr {
	case SYS_READ, SYS_READV, SYS_PREAD64, SYS_PREADV, SYS_PREADV2:
		p.io.callsRead.add(int(ret))
	case SYS_WRITE, SYS_WRITEV, SYS_PWRITE64, SYS_PWRITEV, SYS_PWRITEV2:
		p.io.callsWrite.add(int(ret))
	case SYS_SENDFILE, SYS_COPY_FILE_RANGE:
		p.io.callsRead.add(int(ret))
		p.io.callsWrite.add(int(ret))
	}
}

// ioText is /proc/<pid>/io.
func (p *Process) ioText() string {
	c := &p.io
	return fmt.Sprintf("rchar: %d\nwchar: %d\nsyscr: %d\nsyscw: %d\nread_bytes: %d\nwrite_bytes: %d\ncancelled_write_bytes: 0\n",
		c.callsRead.bytes.Load(), c.callsWrite.bytes.Load(), c.callsRead.count.Load(), c.callsWrite.count.Load(),
		c.filesRead.bytes.Load(), c.filesWrite.bytes.Load())
}
