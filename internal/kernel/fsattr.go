package kernel

// The inode flags and the quota project of files and directories, as ext4
// has them (FS_IOC_GETFLAGS, FS_IOC_FSGETXATTR): Android's vold gives each
// app's directories under /data/media a project (SetQuotaProjectId) and has
// them inherit it, and failed to make them when it could not (apps'
// Android/data/PKG/cache: "Failed to ensure"). bacon keeps no quotas, so
// these are kept and read back, nothing more. The flags that would change
// what may be done with a file (immutable, append only) are not taken.

import (
	"encoding/binary"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	fsIocGetflags   = 0x80086601 // _IOR('f', 1, long)
	fsIocSetflags   = 0x40086602 // _IOW('f', 2, long)
	fsIocFsgetxattr = 0x801c581f // _IOR('X', 31, struct fsxattr)
	fsIocFssetxattr = 0x401c5820 // _IOW('X', 32, struct fsxattr)

	fsSyncFl        = 0x00000008
	fsNodumpFl      = 0x00000040
	fsNoatimeFl     = 0x00000080
	fsProjinheritFl = 0x20000000

	fsXflagSync        = 0x00000020
	fsXflagNoatime     = 0x00000040
	fsXflagNodump      = 0x00000080
	fsXflagProjinherit = 0x00000200

	fsxattrSize = 28 // xflags, extsize, nextents, projid, cowextsize, 8 bytes of padding
)

// fsAttrFlags are the flags that may be set: they change nothing here.
const fsAttrFlags = fsSyncFl | fsNodumpFl | fsNoatimeFl | fsProjinheritFl

// fsXflags are the struct fsxattr flags of the inode flags.
var fsXflags = [...][2]uint32{
	{fsSyncFl, fsXflagSync},
	{fsNoatimeFl, fsXflagNoatime},
	{fsNodumpFl, fsXflagNodump},
	{fsProjinheritFl, fsXflagProjinherit},
}

func flagsToX(fl uint32) (x uint32) {
	for _, m := range fsXflags {
		if fl&m[0] != 0 {
			x |= m[1]
		}
	}
	return x
}

// xToFlags converts xflags to inode flags; ok is false if some have none.
func xToFlags(x uint32) (fl uint32, ok bool) {
	for _, m := range fsXflags {
		if x&m[1] != 0 {
			fl |= m[0]
			x &^= m[1]
		}
	}
	return fl, x == 0
}

// fsAttrIoctl answers the ioctls above for n, a file or directory of a
// file system (not of /proc, nor a device); handled is false for others.
func (t *Thread) fsAttrIoctl(n *vfs.Inode, cmd, arg uint64) (r uint64, handled bool) {
	switch cmd {
	case fsIocGetflags, fsIocSetflags, fsIocFsgetxattr, fsIocFssetxattr:
	default:
		return 0, false
	}
	if n == nil || !(n.IsReg() || n.IsDir()) || n.Gen != nil || n.GenDir != nil || n.Dev != nil || n.FS == procFS {
		return 0, false
	}
	set := cmd == fsIocSetflags || cmd == fsIocFssetxattr
	if set {
		if n.ReadOnly() {
			return errno(EROFS), true
		}
		if !t.P.Creds.owns(n) && !t.capable(capFOwner) {
			return errno(EPERM), true
		}
	}
	a := n.GetAttrs()
	switch cmd {
	case fsIocGetflags:
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], a.Flags)
		if err := t.P.MM.CopyOut(arg, b[:]); err != nil {
			return errno(EFAULT), true
		}
	case fsIocSetflags:
		var b [4]byte
		if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
			return errno(EFAULT), true
		}
		fl := binary.LittleEndian.Uint32(b[:])
		if fl&^fsAttrFlags != 0 {
			return errno(EOPNOTSUPP), true
		}
		a.Flags = fl
		n.SetAttrs(a)
	case fsIocFsgetxattr:
		var b [fsxattrSize]byte
		binary.LittleEndian.PutUint32(b[0:], flagsToX(a.Flags))
		binary.LittleEndian.PutUint32(b[12:], a.ProjID)
		if err := t.P.MM.CopyOut(arg, b[:]); err != nil {
			return errno(EFAULT), true
		}
	case fsIocFssetxattr:
		var b [fsxattrSize]byte
		if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
			return errno(EFAULT), true
		}
		fl, ok := xToFlags(binary.LittleEndian.Uint32(b[0:]))
		if !ok {
			return errno(EOPNOTSUPP), true
		}
		a.Flags, a.ProjID = fl, binary.LittleEndian.Uint32(b[12:])
		n.SetAttrs(a)
	}
	return 0, true
}
