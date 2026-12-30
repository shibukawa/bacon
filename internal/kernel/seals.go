package kernel

import (
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// File seals of memfds (fcntl F_ADD_SEALS, F_GET_SEALS), as Linux's
// mm/memfd.c: what may no longer be done to the file's contents.
const (
	F_SEAL_SEAL         = 0x1  // no more seals
	F_SEAL_SHRINK       = 0x2  // no truncating to less
	F_SEAL_GROW         = 0x4  // no growing
	F_SEAL_WRITE        = 0x8  // no writes, no writable shared mappings
	F_SEAL_FUTURE_WRITE = 0x10 // the same, but mappings made before stay writable
	F_SEAL_EXEC         = 0x20 // no change of the execute bits
	allSeals            = 0x3f
)

// addSeals is F_ADD_SEALS on f, a file that takes seals. Linux also
// refuses F_SEAL_WRITE (EBUSY) while there are writable shared mappings;
// here the seal stops new ones and writes through the file.
func addSeals(f *File, seals uint32) error {
	if !f.Writable() {
		return EPERM
	}
	if seals&^allSeals != 0 {
		return EINVAL
	}
	n := f.Inode
	for {
		old := n.Seals.Load()
		if old&F_SEAL_SEAL != 0 {
			return EPERM
		}
		if n.Seals.CompareAndSwap(old, old|seals) {
			return nil
		}
	}
}

// sealsAllowWrite says whether n's seals let n bytes be written at off.
func sealsAllowWrite(n *vfs.Inode, off, size int64) error {
	s := n.Seals.Load()
	if s == 0 {
		return nil
	}
	if s&(F_SEAL_WRITE|F_SEAL_FUTURE_WRITE) != 0 {
		return EPERM
	}
	if s&F_SEAL_GROW != 0 && off+size > n.Size() {
		return EPERM
	}
	return nil
}

// sealsAllowSize says whether n's seals let it be truncated to size.
func sealsAllowSize(n *vfs.Inode, size int64) error {
	s := n.Seals.Load()
	if s == 0 {
		return nil
	}
	cur := n.Size()
	if size < cur && s&F_SEAL_SHRINK != 0 || size > cur && s&F_SEAL_GROW != 0 {
		return EPERM
	}
	return nil
}
