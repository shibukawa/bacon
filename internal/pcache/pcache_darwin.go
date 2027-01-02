package pcache

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/cfunc"
)

var (
	shmOpen   = cfunc.New("", "shm_open") // int shm_open(const char *, int, ...)
	shmUnlink = cfunc.New("", "shm_unlink")
)

// The cache is a file in the user's temporary directory (which backups
// leave out, and which the system empties of files unused for days): its
// pages are the system's file cache, which it may take back under pressure
// once they are written to the file (in the background), and reads again
// when they are used. As shared memory (shm_open, what it is when there is
// no file) they stay in memory, or are compressed or swapped out. The
// guest maps them read-only.
//
// Both outlive the processes that use them, until unlinked; Open starts
// afresh when all of them have ended.
const osDefaultMB = 4096 // see DefaultMB

const sharedPersists = true

func filePath(name string) string { return filepath.Join(os.TempDir(), name) }

// mapShared maps the named cache, creating it with total bytes if needed;
// a new one is zeroed. An existing one keeps its size.
func mapShared(name, root string, total uint64) (unsafe.Pointer, error) {
	fd, err := openFile(name, total)
	file := err == nil
	if !file {
		if fd, err = openShm(name, total); err != nil {
			return nil, err
		}
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("pcache: fstat: %w", err)
	}
	b, err := syscall.Mmap(fd, 0, int(st.Size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("pcache: mmap: %w", err)
	}
	base := unsafe.Pointer(&b[0])
	mapped.Store(base, b)
	fds.Store(base, fd)
	if file {
		files.Store(base, true)
	}
	return base, nil
}

var files sync.Map // base -> true for a cache in a file

// openFile opens the cache's file, making it if needed. Its data pages
// take disk space as they are written (fill), and a write can fail; the
// index before them is stored to through the mapping, where a full disk
// would be a SIGBUS, so its space is taken at once (indexSize).
func openFile(name string, total uint64) (int, error) {
	path := filePath(name)
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return -1, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	if st.Size != 0 {
		return fd, nil
	}
	fs := unix.Fstore_t{Flags: unix.F_ALLOCATEALL, Posmode: unix.F_PEOFPOSMODE, Length: int64(indexSize(total))}
	if err := unix.FcntlFstore(uintptr(fd), unix.F_PREALLOCATE, &fs); err != nil {
		syscall.Close(fd)
		os.Remove(path)
		return -1, err
	}
	if err := syscall.Ftruncate(fd, int64(total)); err != nil {
		syscall.Close(fd)
		os.Remove(path)
		return -1, err
	}
	// The shared memory of an earlier bacon's cache would stay until the
	// Mac restarts: those that map it keep it while they run.
	unlinkShm(name)
	return fd, nil
}

// indexSize is at least the part of a cache of total bytes before its data
// pages: a header page, and for each data page (4 KiB or more) an entry of
// entSz bytes and up to two buckets, rounded up to 2 MiB.
func indexSize(total uint64) uint64 { return min(total, total/64+4<<20) }

func unlinkShm(name string) {
	if cname, err := syscall.BytePtrFromString("/" + name); err == nil {
		shmUnlink.Call(uintptr(unsafe.Pointer(cname)))
	}
}

// openShm opens the named shared memory object, creating it with total
// bytes if needed.
func openShm(name string, total uint64) (int, error) {
	cname, err := syscall.BytePtrFromString("/" + name) // macOS allows 31 bytes
	if err != nil {
		return -1, fmt.Errorf("pcache: shm_open: %w", err)
	}
	r, errno := shmOpen.CallVariadic(uintptr(unsafe.Pointer(cname)), syscall.O_RDWR|syscall.O_CREAT, 0o600)
	fd := int(int32(r))
	if fd < 0 {
		return -1, fmt.Errorf("pcache: shm_open: %w", errno)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return -1, fmt.Errorf("pcache: fstat: %w", err)
	}
	if st.Size == 0 {
		// The size of a shared memory object can only be set once.
		if err := syscall.Ftruncate(fd, int64(total)); err != nil {
			syscall.Close(fd)
			return -1, fmt.Errorf("pcache: ftruncate: %w", err)
		}
	}
	return fd, nil
}

var fds sync.Map // base -> the object's descriptor, for fill

// fill writes data page i with a write to the file, which fails if the
// disk is full. Where the cache is shared memory it writes through a
// mapping of its own, which it removes again: the footprint of a process
// (what Activity Monitor shows) counts a page once for each address space
// that maps it written, and the guest's is one, so a page loaded through
// the view would count twice while the guest uses it.
func (c *Cache) fill(i uint32, write func([]byte)) bool {
	fd, ok := fds.Load(c.base)
	if !ok {
		write(c.Page(i))
		return true
	}
	off := uintptr(c.data) - uintptr(c.base) + uintptr(i)*uintptr(c.unit)
	if _, ok := files.Load(c.base); ok {
		bp := fillBufs.Get().(*[]byte)
		defer fillBufs.Put(bp)
		b := (*bp)[:c.unit]
		write(b)
		n, err := syscall.Pwrite(fd.(int), b, int64(off))
		return err == nil && n == len(b)
	}
	ps := uintptr(os.Getpagesize())
	at := off &^ (ps - 1)
	ps = max(ps, uintptr(c.unit))
	if b, err := syscall.Mmap(fd.(int), int64(at), int(ps), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED); err == nil {
		write(b[off-at:][:c.unit])
		syscall.Munmap(b)
		return true
	}
	write(c.Page(i))
	return true
}

var fillBufs = sync.Pool{New: func() any { b := make([]byte, BlockSize); return &b }}

// recreateShared replaces the object mapped at old by a new, zeroed one.
// Called with the lock held, when no other process uses it.
func recreateShared(name, root string, total uint64, old unsafe.Pointer) (unsafe.Pointer, error) {
	files.Delete(old)
	if b, ok := mapped.LoadAndDelete(old); ok {
		syscall.Munmap(b.([]byte))
	}
	if fd, ok := fds.LoadAndDelete(old); ok {
		syscall.Close(fd.(int))
	}
	os.Remove(filePath(name))
	unlinkShm(name)
	return mapShared(name, root, total)
}
