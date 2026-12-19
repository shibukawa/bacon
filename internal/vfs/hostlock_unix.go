//go:build darwin || linux

package vfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	. "github.com/shibukawa/bacon/internal/linux"
)

// hostLockSys is the lock descriptor of a HostLock (see hostlock.go): open
// while the container holds a lock, closed (dropping all) when it holds none.
type hostLockSys struct {
	f        *os.File
	fd       int
	open     bool
	writable bool // opened for writing: write locks need it
	off      bool // the host cannot lock this file: leave it to the kernel
}

// get returns the lock descriptor, opening it if needed. ok is false if the
// host cannot take a lock of the type.
func (s *hostLockSys) get(l *HostLock, write bool) (fd int, ok bool) {
	if s.off {
		return -1, false
	}
	if !s.open {
		p := l.path()
		if p == "" {
			return -1, false
		}
		// Read and write: one description holds both kinds of lock. If the
		// file is not writable, read locks still work. Through the bind
		// mount's root, as the file's data (hostRoot).
		f, err := l.h.root.open(p, os.O_RDWR|unix.O_NOCTTY)
		s.writable = err == nil
		if err != nil {
			f, err = l.h.root.open(p, os.O_RDONLY|unix.O_NOCTTY)
		}
		if err != nil {
			return -1, false
		}
		s.f, s.fd, s.open = f, int(f.Fd()), true
	}
	if write && !s.writable {
		return -1, false
	}
	return s.fd, true
}

// hostLockErr turns the error of a lock call into EAGAIN for a conflict and
// nil for the rest, which is not the guest's to see: the kernel's own locks
// still hold. EINVAL means the host has no OFD locks: stop trying.
func (s *hostLockSys) hostLockErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EACCES), errors.Is(err, unix.EWOULDBLOCK):
		return EAGAIN
	case errors.Is(err, unix.EINVAL):
		s.off = true
	}
	return nil
}

func (s *hostLockSys) setRange(l *HostLock, start, end int64, t LockType) error {
	start, n, ok := recordRange(start, end)
	if !ok {
		return nil
	}
	if t == LockNone && !s.open {
		return nil
	}
	fd, ok := s.get(l, t == LockWrite)
	if !ok {
		return nil
	}
	fl := unix.Flock_t{Type: flockType(t), Whence: 0, Start: start, Len: n}
	return s.hostLockErr(unix.FcntlFlock(uintptr(fd), ofdSetlk, &fl))
}

func (s *hostLockSys) test(l *HostLock, start, end int64, write bool) (HostConflict, bool) {
	start, n, ok := recordRange(start, end)
	if !ok {
		return HostConflict{}, false
	}
	fd, ok := s.get(l, false)
	if !ok {
		return HostConflict{}, false
	}
	fl := unix.Flock_t{Type: flockType(LockRead), Whence: 0, Start: start, Len: n}
	if write {
		fl.Type = flockType(LockWrite)
	}
	if err := unix.FcntlFlock(uintptr(fd), ofdGetlk, &fl); err != nil || fl.Type == unix.F_UNLCK {
		s.hostLockErr(err)
		return HostConflict{}, false
	}
	c := HostConflict{Write: fl.Type == unix.F_WRLCK, Start: fl.Start, End: lockMax}
	if fl.Len > 0 {
		c.End = guestEnd(fl.Start + fl.Len - 1)
	}
	return c, true
}

func (s *hostLockSys) close() {
	if s.open {
		s.f.Close()
		s.f, s.open, s.writable = nil, false, false
	}
}

func flockType(t LockType) int16 {
	switch t {
	case LockRead:
		return unix.F_RDLCK
	case LockWrite:
		return unix.F_WRLCK
	}
	return unix.F_UNLCK
}

// lockLen is l_len for the bytes start..end: 0 is to the end of the file.
func lockLen(start, end int64) int64 {
	if end == lockMax {
		return 0
	}
	return end - start + 1
}
