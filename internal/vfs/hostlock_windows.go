package vfs

import (
	"golang.org/x/sys/windows"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Windows host locks (see hostlock.go): LockFileEx on a handle of their own,
// in the bytes beyond 2^63 where no data can be, since Windows locks keep
// other handles (bacon's data handle too) from reading and writing what they
// cover.
//
// Windows does not split or merge locks: an unlock must name a range exactly
// as it was locked, and an exclusive lock may not overlap any other lock,
// even of the same handle. So the handle's locks are kept in regions, and a
// change unlocks the regions it touches and locks again what is left of
// them. A change of type is not atomic: another process may lock the bytes
// in between, and then the old lock is gone too.

type winRegion struct {
	start, end int64 // guest bytes, inclusive
	t          LockType
}

type hostLockSys struct {
	h       windows.Handle
	open    bool
	off     bool
	regions []winRegion
	flockT  LockType
}

const (
	winRecordBase = uint64(1) << 63
	winFlockByte  = winRecordBase - 1
)

func (s *hostLockSys) get(l *HostLock) bool {
	if s.off {
		return false
	}
	if s.open {
		return true
	}
	p := l.path()
	if p == "" {
		return false
	}
	// Read access is enough for both kinds of lock, and does not keep
	// programs that share no write access out.
	h, err := openLock(p)
	if err != nil {
		return false
	}
	s.h, s.open = h, true
	return true
}

func openLock(path string) (windows.Handle, error) {
	if brokered(path) {
		return askOpen(path, windows.GENERIC_READ, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_NON_DIRECTORY_FILE)
	}
	u, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(u, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

// lockAt locks n bytes at host offset off without waiting.
func (s *hostLockSys) lockAt(off, n uint64, t LockType) error {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if t == LockWrite {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	ov := windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
	err := windows.LockFileEx(s.h, flags, 0, uint32(n), uint32(n>>32), &ov)
	switch err {
	case nil:
		return nil
	case windows.ERROR_LOCK_VIOLATION, windows.ERROR_IO_PENDING:
		return EAGAIN
	}
	return nil // the file system cannot lock: the kernel's locks still hold
}

func (s *hostLockSys) unlockAt(off, n uint64) {
	ov := windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
	windows.UnlockFileEx(s.h, 0, uint32(n), uint32(n>>32), &ov)
}

// hostRange maps the guest bytes start..end beyond 2^63.
func hostRange(start, end int64) (uint64, uint64) {
	return winRecordBase + uint64(start), uint64(end-start) + 1
}

func (s *hostLockSys) lockRegion(r winRegion) error {
	off, n := hostRange(r.start, r.end)
	return s.lockAt(off, n, r.t)
}

func (s *hostLockSys) unlockRegion(r winRegion) {
	off, n := hostRange(r.start, r.end)
	s.unlockAt(off, n)
}

func (s *hostLockSys) setRange(l *HostLock, start, end int64, t LockType) error {
	if t == LockNone && !s.open {
		return nil
	}
	if !s.get(l) {
		return nil
	}
	var keep, hit []winRegion
	for _, r := range s.regions {
		if r.end < start || r.start > end {
			keep = append(keep, r)
		} else {
			hit = append(hit, r)
		}
	}
	for _, r := range hit {
		s.unlockRegion(r)
	}
	if t != LockNone {
		if err := s.lockRegion(winRegion{start, end, t}); err != nil {
			for _, r := range hit {
				s.lockRegion(r) // as it was, if nobody came between
			}
			return err
		}
		keep = append(keep, winRegion{start, end, t})
	}
	// What the change does not cover stays locked.
	for _, r := range hit {
		if r.start < start {
			left := winRegion{r.start, start - 1, r.t}
			if s.lockRegion(left) == nil {
				keep = append(keep, left)
			}
		}
		if r.end > end {
			right := winRegion{end + 1, r.end, r.t}
			if s.lockRegion(right) == nil {
				keep = append(keep, right)
			}
		}
	}
	s.regions = keep
	return nil
}

func (s *hostLockSys) flock(l *HostLock, t LockType) error {
	if t == s.flockT {
		return nil
	}
	if !s.get(l) {
		return nil
	}
	if s.flockT != LockNone {
		s.unlockAt(winFlockByte, 1)
		s.flockT = LockNone
	}
	if t == LockNone {
		return nil
	}
	if err := s.lockAt(winFlockByte, 1, t); err != nil {
		return err
	}
	s.flockT = t
	return nil
}

// test tries the lock and takes it back. Bytes the handle holds itself are
// not tried: an exclusive lock would fail against them.
func (s *hostLockSys) test(l *HostLock, start, end int64, write bool) (HostConflict, bool) {
	for _, r := range s.regions {
		if r.start <= end && start <= r.end {
			return HostConflict{}, false
		}
	}
	if !s.get(l) {
		return HostConflict{}, false
	}
	t := LockRead
	if write {
		t = LockWrite
	}
	off, n := hostRange(start, end)
	if s.lockAt(off, n, t) == nil {
		s.unlockAt(off, n)
		return HostConflict{}, false
	}
	// Windows does not tell what is in the way. If a read lock can be had,
	// it is a read lock.
	c := HostConflict{Write: true, Start: start, End: end}
	if write && s.lockAt(off, n, LockRead) == nil {
		s.unlockAt(off, n)
		c.Write = false
	}
	return c, true
}

func (s *hostLockSys) close() {
	if s.open {
		windows.CloseHandle(s.h) // drops its locks
		s.open, s.regions, s.flockT = false, nil, LockNone
	}
}
