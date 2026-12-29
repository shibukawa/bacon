package kernel

// /dev/ashmem, Android's shared memory: each open is a region, named and
// sized by ioctl, then mapped (MAP_SHARED) and passed to other processes as
// a file descriptor. Android 14 uses it unless sys.use_memfd is set. Pages
// are never purged here: unpinned memory stays, and pinning it again
// reports that it was kept.

import (
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	ashmemMinor = 59 // misc, below binder's (binderMinor)

	ashmemSetName       = 0x41007701
	ashmemGetName       = 0x81007702
	ashmemSetSize       = 0x40087703
	ashmemGetSize       = 0x7704
	ashmemSetProtMask   = 0x40087705
	ashmemGetProtMask   = 0x7706
	ashmemPin           = 0x40087707
	ashmemUnpin         = 0x40087708
	ashmemGetPinStatus  = 0x7709
	ashmemPurgeAllCache = 0x770a
	ashmemGetFileID     = 0x8008770b

	ashmemNotPurged = 0
)

func (k *Kernel) setupAshmem(dev *vfs.Inode) {
	// Also by the boot's ID, as Android's ueventd names it again, which is
	// where libcutils looks (Android 17's only there).
	for _, name := range []string{"ashmem", "ashmem" + k.bootID} {
		n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
		n.Rdev = vfs.Mkdev(10, ashmemMinor)
		dev.SetChild(name, n)
	}
}

type ashmemFile struct {
	fileBase
	k    *Kernel
	mu   sync.Mutex
	name string
	size uint64
	prot uint64
	obj  *mm.SharedObject
	id   uint64
}

var ashmemIDs struct {
	sync.Mutex
	next uint64
}

func (k *Kernel) openAshmem() FileOps {
	ashmemIDs.Lock()
	ashmemIDs.next++
	id := ashmemIDs.next
	ashmemIDs.Unlock()
	return &ashmemFile{k: k, prot: mm.PROT_READ | mm.PROT_WRITE | mm.PROT_EXEC, id: id}
}

// Stat is that of /dev/ashmem: libcutils tells an ashmem fd by its rdev.
func (a *ashmemFile) Stat(*File) (Stat, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return Stat{Mode: S_IFCHR | 0o666, Rdev: vfs.Mkdev(10, ashmemMinor), Nlink: 1, Blksize: 4096, Ino: a.id}, nil
}

func (a *ashmemFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	as := t.P.MM
	switch cmd {
	case ashmemSetName:
		if a.obj != nil {
			return 0, EINVAL
		}
		s, err := as.CopyInString(arg, 256)
		if err != nil {
			return 0, EFAULT
		}
		a.name = s
		return 0, nil
	case ashmemGetName:
		b := make([]byte, 256)
		copy(b, a.name)
		return 0, as.CopyOut(arg, b[:len(a.name)+1])
	case ashmemSetSize:
		if a.obj != nil {
			return 0, EINVAL
		}
		a.size = arg
		return 0, nil
	case ashmemGetSize:
		return a.size, nil
	case ashmemSetProtMask:
		if arg&^a.prot != 0 {
			return 0, EINVAL // only taken away
		}
		a.prot = arg
		return 0, nil
	case ashmemGetProtMask:
		return a.prot, nil
	case ashmemPin, ashmemUnpin:
		return ashmemNotPurged, nil
	case ashmemGetPinStatus:
		return 1, nil // ASHMEM_IS_PINNED
	case ashmemPurgeAllCache:
		return 0, nil
	case ashmemGetFileID:
		var b [8]byte
		ble.PutUint64(b[:], a.id)
		return 0, as.CopyOut(arg, b[:])
	}
	return 0, ENOTTY
}

// Mmap maps the region, made at the first mapping with its size.
func (a *ashmemFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.size == 0 {
		return nil, 0, EINVAL
	}
	if off+length > (a.size+4095)&^4095 {
		return nil, 0, EINVAL
	}
	if a.obj == nil {
		a.obj = mm.NewSharedObject(a.k.M.Mem, nil)
	}
	return a.obj, off, nil
}

func (a *ashmemFile) Release() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.obj != nil {
		a.obj.Release()
		a.obj = nil
	}
}
