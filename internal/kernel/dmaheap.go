package kernel

// DMA-BUF heaps (/dev/dma_heap/system and system-uncached) for Android:
// Codec2 allocates the buffers of codecs there, and stops without them. An
// allocation is shared memory handed out as a dma-buf fd, which is mapped,
// told its size by lseek, and passed to other processes; there is no device
// to share it with, so syncing it does nothing.

import (
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	dmaHeapMajor = 250 // a dynamic major, as Linux gives the heaps one

	dmaHeapIoctlAlloc = 0xc0184800 // DMA_HEAP_IOCTL_ALLOC
	dmaBufIoctlSync   = 0x40086200 // DMA_BUF_IOCTL_SYNC
	dmaBufSetNameA    = 0x40046201 // DMA_BUF_SET_NAME_A
	dmaBufSetNameB    = 0x40086201 // DMA_BUF_SET_NAME_B

	dmaHeapMaxAlloc = 1 << 30
)

var dmaHeapNames = []string{"system", "system-uncached"}

func (k *Kernel) setupDmaHeaps(dev *vfs.Inode) {
	dir := vfs.NewInode(dev.FS, S_IFDIR|0o755)
	dev.SetChild("dma_heap", dir)
	for i, name := range dmaHeapNames {
		n := vfs.NewInode(dev.FS, S_IFCHR|0o444)
		n.Rdev = vfs.Mkdev(dmaHeapMajor, uint32(i))
		dir.SetChild(name, n)
	}
}

// dmaHeapFile is an open heap: it only allocates.
type dmaHeapFile struct {
	fileBase
	k *Kernel
}

func (h *dmaHeapFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd != dmaHeapIoctlAlloc {
		return 0, ENOTTY
	}
	var b [24]byte // len, fd, fd_flags, heap_flags
	if t.P.MM.CopyIn(arg, b[:]) != nil {
		return 0, EFAULT
	}
	size := (ble.Uint64(b[0:]) + 4095) &^ 4095
	flags := ble.Uint32(b[12:])
	if size == 0 || size > dmaHeapMaxAlloc || flags&^(O_ACCMODE|O_CLOEXEC) != 0 {
		return 0, EINVAL
	}
	db := &dmaHeapBuf{size: size, obj: mm.NewSharedObject(h.k.M.Mem, nil)}
	fd := t.newFD(NewFile(db, nil, int(flags)&O_ACCMODE|O_RDWR, "/dmabuf:"), flags&O_CLOEXEC != 0)
	if int64(fd) < 0 {
		return fd, nil
	}
	ble.PutUint32(b[8:], uint32(fd))
	if t.P.MM.CopyOut(arg, b[:]) != nil {
		return 0, EFAULT
	}
	return 0, nil
}

// dmaHeapBuf is a dma-buf of a heap.
type dmaHeapBuf struct {
	fileBase
	mu   sync.Mutex
	size uint64
	obj  *mm.SharedObject
	q    WaitQueue
}

func (d *dmaHeapBuf) Queue() *WaitQueue            { return &d.q }
func (d *dmaHeapBuf) Readiness(mask uint32) uint32 { return (POLLIN | POLLOUT) & mask }
func (d *dmaHeapBuf) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFREG | 0o600, Size: int64(d.size), Nlink: 1, Blksize: 4096}, nil
}
func (d *dmaHeapBuf) Seek(_ *File, off int64, whence int) (int64, error) {
	return dmabufSeek(off, whence, d.size)
}
func (d *dmaHeapBuf) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	if off+length > d.size {
		return nil, 0, EINVAL
	}
	return d.obj, off, nil
}
func (d *dmaHeapBuf) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	switch cmd {
	case dmaBufIoctlSync, dmaBufSetNameA, dmaBufSetNameB:
		return 0, nil
	}
	return 0, ENOTTY
}
func (d *dmaHeapBuf) Release() { d.obj.Release() }
