package vfs

import "golang.org/x/sys/unix"

// OFD lock commands (Linux 3.15).
const (
	ofdSetlk = unix.F_OFD_SETLK
	ofdGetlk = unix.F_OFD_GETLK
)

// recordRange returns l_start and l_len of a record lock on start..end.
// Linux has flock locks apart: the whole range is the guest's.
func recordRange(start, end int64) (int64, int64, bool) {
	return start, lockLen(start, end), true
}

// guestEnd returns the last byte of a host record lock for the guest.
func guestEnd(end int64) int64 { return end }

// flock takes the host flock lock with flock(2).
func (s *hostLockSys) flock(l *HostLock, t LockType) error {
	how := unix.LOCK_UN
	switch t {
	case LockRead:
		how = unix.LOCK_SH | unix.LOCK_NB
	case LockWrite:
		how = unix.LOCK_EX | unix.LOCK_NB
	}
	if t == LockNone && !s.open {
		return nil
	}
	fd, ok := s.get(l, false) // flock(2) needs no write access
	if !ok {
		return nil
	}
	err := unix.Flock(fd, how)
	if err == unix.EINVAL {
		return nil // not off: record locks may still work
	}
	return s.hostLockErr(err)
}
