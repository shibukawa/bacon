package vfs

import "golang.org/x/sys/unix"

// OFD lock commands of macOS. xnu has them (sys/fcntl.h, under PRIVATE),
// with the semantics of Linux: the locks belong to the open file description,
// conflict with POSIX and flock locks of other descriptions, and survive the
// close of other descriptors of the file.
const (
	ofdSetlk = 90 // F_OFD_SETLK
	ofdGetlk = 92 // F_OFD_GETLK
)

// flockByte is where the record lock that stands for a guest flock lock is:
// on macOS flock and record locks are the same (see hostlock.go).
const flockByte = lockMax

// recordRange returns l_start and l_len of a record lock on start..end,
// which stops before flockByte.
func recordRange(start, end int64) (int64, int64, bool) {
	if start >= flockByte {
		return 0, 0, false
	}
	end = min(end, flockByte-1)
	return start, end - start + 1, true
}

// guestEnd returns the last byte of a host record lock for the guest: up to
// flockByte is to the end of the file.
func guestEnd(end int64) int64 {
	if end >= flockByte-1 {
		return lockMax
	}
	return end
}

// flock takes the host flock lock as a record lock of flockByte. A host
// program's flock(2) sees it, being a lock of the whole file.
func (s *hostLockSys) flock(l *HostLock, t LockType) error {
	if t == LockNone && !s.open {
		return nil
	}
	fd, ok := s.get(l, t == LockWrite)
	if !ok {
		return nil
	}
	fl := unix.Flock_t{Type: flockType(t), Whence: 0, Start: flockByte, Len: 1}
	return s.hostLockErr(unix.FcntlFlock(uintptr(fd), ofdSetlk, &fl))
}
