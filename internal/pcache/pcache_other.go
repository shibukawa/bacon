//go:build !windows && !darwin && !linux

package pcache

import (
	"errors"
	"unsafe"
)

// The cross-process cache is only implemented on Windows so far: Open fails and
// Default returns nil, so containers read image files without it.

// Supported reports whether the cache works on this OS.
const Supported = false

var errUnsupported = errors.New("pcache: not supported on this OS yet")

type osLock struct{}

func newLock(name, root string) (osLock, error) { return osLock{}, errUnsupported }

func (l osLock) close() {}

func mapShared(name, root string, total uint64) (unsafe.Pointer, error) { return nil, errUnsupported }

const osDefaultMB = 1024 // see DefaultMB

const sharedPersists = false

func recreateShared(name, root string, total uint64, old unsafe.Pointer) (unsafe.Pointer, error) {
	return nil, errUnsupported
}

func (c *Cache) lock()   {}
func (c *Cache) unlock() {}

func processAlive(pid uint32, created uint64) bool { return false }

func self() (uint32, uint64) { return 0, 0 }
