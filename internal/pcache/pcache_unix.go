//go:build darwin || linux

package pcache

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/shibukawa/bacon/internal/hostos"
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

func newLock(name, root string) (osLock, error) {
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

var mapped sync.Map // base -> mapping, for recreateShared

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
