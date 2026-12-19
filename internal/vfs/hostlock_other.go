//go:build !darwin && !linux && !windows

package vfs

// Other hosts do not lock host files: the kernel's locks hold within the
// container only.
type hostLockSys struct{}

func (s *hostLockSys) setRange(l *HostLock, start, end int64, t LockType) error { return nil }
func (s *hostLockSys) flock(l *HostLock, t LockType) error                      { return nil }
func (s *hostLockSys) test(l *HostLock, start, end int64, write bool) (HostConflict, bool) {
	return HostConflict{}, false
}
func (s *hostLockSys) close() {}
