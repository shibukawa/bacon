package pcache

import (
	"fmt"
	"syscall"
	"unsafe"

	"github.com/shibukawa/bacon/internal/cfunc"
)

var (
	shmOpen   = cfunc.New("", "shm_open") // int shm_open(const char *, int, ...)
	shmUnlink = cfunc.New("", "shm_unlink")
)

// POSIX shared memory outlives the processes that use it, until it is
// unlinked; Open starts afresh when all of them have ended.
const sharedPersists = true

// mapShared maps the named shared memory object, creating it with total
// bytes if needed; a new one is zeroed. An existing one keeps its size.
func mapShared(name string, total uint64) (unsafe.Pointer, error) {
	cname, err := syscall.BytePtrFromString("/" + name) // macOS allows 31 bytes
	if err != nil {
		return nil, fmt.Errorf("pcache: shm_open: %w", err)
	}
	r, errno := shmOpen.CallVariadic(uintptr(unsafe.Pointer(cname)), syscall.O_RDWR|syscall.O_CREAT, 0o600)
	fd := int(int32(r))
	if fd < 0 {
		return nil, fmt.Errorf("pcache: shm_open: %w", errno)
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("pcache: fstat: %w", err)
	}
	size := uint64(st.Size)
	if size == 0 {
		// The size of a shared memory object can only be set once.
		if err := syscall.Ftruncate(fd, int64(total)); err != nil {
			return nil, fmt.Errorf("pcache: ftruncate: %w", err)
		}
		size = total
	}
	b, err := syscall.Mmap(fd, 0, int(size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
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
	cname, err := syscall.BytePtrFromString("/" + name)
	if err != nil {
		return nil, fmt.Errorf("pcache: shm_unlink: %w", err)
	}
	shmUnlink.Call(uintptr(unsafe.Pointer(cname)))
	return mapShared(name, total)
}
