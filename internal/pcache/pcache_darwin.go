package pcache

/*
#include <sys/mman.h>
#include <fcntl.h>
#include <errno.h>
#include <stdlib.h>

// shm_open is variadic, which cgo cannot call.
static int tct_shm_open(const char *name, int *err) {
	int fd = shm_open(name, O_RDWR | O_CREAT, 0600);
	if (fd < 0) *err = errno;
	return fd;
}

static int tct_shm_unlink(const char *name) { return shm_unlink(name); }
*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	"github.com/shibukawa/tct/internal/hostos"
)

// Supported reports whether the cache works on this OS.
const Supported = true

// osLock is an flock on a file in the user's temporary directory, which the
// system releases when its holder dies, plus a mutex for the goroutines of
// this process (an flock is per open file, not per thread).
type osLock struct {
	mu *sync.Mutex
	f  *os.File
}

func newLock(name string) (osLock, error) {
	f, err := os.OpenFile(filepath.Join(os.TempDir(), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return osLock{}, fmt.Errorf("pcache: lock: %w", err)
	}
	return osLock{&sync.Mutex{}, f}, nil
}

func (l osLock) close() { l.f.Close() }

func (c *Cache) lock() {
	c.mutex.mu.Lock()
	for syscall.Flock(int(c.mutex.f.Fd()), syscall.LOCK_EX) == syscall.EINTR {
	}
}

func (c *Cache) unlock() {
	syscall.Flock(int(c.mutex.f.Fd()), syscall.LOCK_UN)
	c.mutex.mu.Unlock()
}

// POSIX shared memory outlives the processes that use it, until it is
// unlinked; Open starts afresh when all of them have ended.
const sharedPersists = true

var mapped sync.Map // base -> size, for recreateShared

// mapShared maps the named shared memory object, creating it with total
// bytes if needed; a new one is zeroed. An existing one keeps its size.
func mapShared(name string, total uint64) (unsafe.Pointer, error) {
	cname := C.CString("/" + name) // macOS allows 31 bytes
	defer C.free(unsafe.Pointer(cname))
	var e C.int
	fd := C.tct_shm_open(cname, &e)
	if fd < 0 {
		return nil, fmt.Errorf("pcache: shm_open: %w", syscall.Errno(e))
	}
	defer syscall.Close(int(fd))
	var st syscall.Stat_t
	if err := syscall.Fstat(int(fd), &st); err != nil {
		return nil, fmt.Errorf("pcache: fstat: %w", err)
	}
	size := uint64(st.Size)
	if size == 0 {
		// The size of a shared memory object can only be set once.
		if err := syscall.Ftruncate(int(fd), int64(total)); err != nil {
			return nil, fmt.Errorf("pcache: ftruncate: %w", err)
		}
		size = total
	}
	b, err := syscall.Mmap(int(fd), 0, int(size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("pcache: mmap: %w", err)
	}
	base := unsafe.Pointer(&b[0])
	mapped.Store(base, b)
	return base, nil
}

// recreateShared replaces the object mapped at old by a new, zeroed one.
// Called with the lock held, when no other process uses it.
func recreateShared(name string, total uint64, old unsafe.Pointer) (unsafe.Pointer, error) {
	if b, ok := mapped.LoadAndDelete(old); ok {
		syscall.Munmap(b.([]byte))
	}
	cname := C.CString("/" + name)
	C.tct_shm_unlink(cname)
	C.free(unsafe.Pointer(cname))
	return mapShared(name, total)
}

// processAlive reports whether pid is still the process that took a slot
// (same start time).
func processAlive(pid uint32, created uint64) bool {
	t := hostos.ProcessStartTime(pid)
	return t != 0 && t == created
}

// self returns this process's ID and start time.
func self() (uint32, uint64) {
	pid := uint32(os.Getpid())
	return pid, hostos.ProcessStartTime(pid)
}
