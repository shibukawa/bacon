package kernel

import (
	"encoding/binary"
	"fmt"
	"strings"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// CapSet is a set of capabilities, one bit each (capabilities(7)).
//
// Linux keeps credentials per thread. Here they belong to the process, which
// is the same for programs that change them through libc.
type CapSet uint64

const (
	S_ISUID = 0o4000
	S_ISGID = 0o2000

	capChown         = 0
	capDACOverride   = 1
	capDACReadSearch = 2
	capFOwner        = 3
	capFSetID        = 4
	capKill          = 5
	capSetGID        = 6
	capSetUID        = 7
	capSetPCap       = 8
	capNetAdmin      = 12
	capNetRaw        = 13
	capIPCOwner      = 15
	capSysChroot     = 18
	capSysPtrace     = 19
	capSysAdmin      = 21
	capSysBoot       = 22
	capBPF           = 39
	capSysNice       = 23
	capSysResource   = 24
	capMknod         = 27
	capSetFCap       = 31
	capLast          = 40

	allCaps CapSet = 1<<(capLast+1) - 1

	// fsCaps go away with a file system user ID of 0.
	fsCaps CapSet = 1<<capChown | 1<<capDACOverride | 1<<capDACReadSearch | 1<<capFOwner |
		1<<capFSetID | 1<<capMknod | 1<<9 /* linux_immutable */ | 1<<32 /* mac_override */

	// DefaultCaps is what Docker gives a container: chown, dac_override,
	// fowner, fsetid, kill, setgid, setuid, setpcap, net_bind_service,
	// net_raw, sys_chroot, mknod, audit_write, setfcap.
	DefaultCaps CapSet = 0xa80425fb
)

// Bits of PR_SET_SECUREBITS. The bit above each one locks it.
const (
	secNoRoot       = 1 << 0
	secNoFixup      = 1 << 2
	secKeepCaps     = 1 << 4
	secNoAmbient    = 1 << 6
	secBits         = secNoRoot | secNoFixup | secKeepCaps | secNoAmbient
	secLocks        = secBits << 1
	xattrCapability = "security.capability"
)

func (s CapSet) has(c int) bool { return s&(1<<c) != 0 }

// WithoutReboot is s without CAP_SYS_BOOT.
func (s CapSet) WithoutReboot() CapSet { return s &^ (1 << capSysBoot) }

// capNames are in the order of the numbers.
var capNames = strings.Fields(`CHOWN DAC_OVERRIDE DAC_READ_SEARCH FOWNER FSETID KILL SETGID SETUID
	SETPCAP LINUX_IMMUTABLE NET_BIND_SERVICE NET_BROADCAST NET_ADMIN NET_RAW IPC_LOCK IPC_OWNER
	SYS_MODULE SYS_RAWIO SYS_CHROOT SYS_PTRACE SYS_PACCT SYS_ADMIN SYS_BOOT SYS_NICE SYS_RESOURCE
	SYS_TIME SYS_TTY_CONFIG MKNOD LEASE AUDIT_WRITE AUDIT_CONTROL SETFCAP MAC_OVERRIDE MAC_ADMIN
	SYSLOG WAKE_ALARM BLOCK_SUSPEND AUDIT_READ PERFMON BPF CHECKPOINT_RESTORE`)

// ContainerCaps is the capability set that docker run's --privileged,
// --cap-add and --cap-drop ask for.
func ContainerCaps(privileged bool, add, drop []string) (CapSet, error) {
	parse := func(names []string) (set CapSet, all bool, err error) {
	next:
		for _, name := range names {
			s := strings.TrimPrefix(strings.ToUpper(name), "CAP_")
			if s == "ALL" {
				all = true
				continue
			}
			for i, n := range capNames {
				if n == s {
					set |= 1 << i
					continue next
				}
			}
			return 0, false, fmt.Errorf("invalid capability %q", name)
		}
		return set, all, nil
	}
	a, addAll, err := parse(add)
	if err != nil {
		return 0, err
	}
	d, dropAll, err := parse(drop)
	switch {
	case err != nil:
		return 0, err
	case privileged:
		return allCaps, nil
	case addAll:
		return allCaps &^ d, nil
	case dropAll:
		return a, nil
	}
	return DefaultCaps&^d | a, nil
}

// fixup adjusts the capabilities after the user IDs changed from old.
func (c *Creds) fixup(old idSet, onlyFS bool) {
	if c.secure&secNoFixup != 0 {
		return
	}
	if onlyFS {
		if old.fs == 0 && c.FSUID != 0 {
			c.effective &^= fsCaps
		} else if old.fs != 0 && c.FSUID == 0 {
			c.effective |= c.permitted & fsCaps
		}
		return
	}
	if old.has(0) && c.UID != 0 && c.EUID != 0 && c.SUID != 0 {
		if c.secure&secKeepCaps == 0 {
			c.permitted, c.effective = 0, 0
		}
		c.ambient = 0
	}
	if old.e == 0 && c.EUID != 0 {
		c.effective = 0
	} else if old.e != 0 && c.EUID == 0 {
		c.effective = c.permitted
	}
}

// fileCaps are the capabilities stored with an executable.
type fileCaps struct {
	permitted, inheritable CapSet
	effective              bool
}

func parseFileCaps(b []byte) (fileCaps, bool) {
	le := binary.LittleEndian
	if len(b) < 12 {
		return fileCaps{}, false
	}
	magic := le.Uint32(b)
	f := fileCaps{CapSet(le.Uint32(b[4:])), CapSet(le.Uint32(b[8:])), magic&1 != 0}
	switch rev := magic >> 24; {
	case rev == 1 && len(b) == 12:
	case rev == 2 && len(b) == 20, rev == 3 && len(b) == 24 && le.Uint32(b[20:]) == 0:
		f.permitted |= CapSet(le.Uint32(b[12:])) << 32
		f.inheritable |= CapSet(le.Uint32(b[16:])) << 32
	default:
		return fileCaps{}, false
	}
	f.permitted &= allCaps
	f.inheritable &= allCaps
	return f, true
}

// exec changes c as executing n does. n is the program itself, or the
// interpreter of a script. secure is AT_SECURE.
func (c *Creds) exec(n *vfs.Inode) (secure bool, err error) {
	old := *c
	var fc fileCaps
	var hasFC bool
	// Windows decides what is in a bind mount, so it can't grant anything.
	if n != nil && n.Host == "" {
		if !c.noNewPrivs {
			if n.Mode&S_ISUID != 0 {
				c.EUID = n.UID
			}
			if n.Mode&(S_ISGID|0o010) == S_ISGID|0o010 {
				c.EGID = n.GID
			}
		}
		fc, hasFC = parseFileCaps(n.Xattr[xattrCapability])
	}
	c.permitted = fc.permitted&c.bounding | fc.inheritable&c.inheritable
	if fc.effective && fc.permitted&^c.permitted != 0 {
		*c = old
		return false, EPERM
	}
	effective := fc.effective
	if c.secure&secNoRoot == 0 && !(hasFC && c.UID != 0 && c.EUID == 0) {
		if c.UID == 0 || c.EUID == 0 {
			c.permitted = c.bounding | c.inheritable
		}
		if c.EUID == 0 {
			effective = true
		}
	}
	if c.noNewPrivs {
		c.permitted &= old.permitted
	}
	setID := c.EUID != c.UID || c.EGID != c.GID
	c.SUID, c.FSUID = c.EUID, c.EUID
	c.SGID, c.FSGID = c.EGID, c.EGID
	if hasFC || setID {
		c.ambient = 0
	}
	c.permitted |= c.ambient
	c.effective = c.ambient
	if effective {
		c.effective = c.permitted
	}
	c.secure &^= secKeepCaps
	return setID || c.UID != 0 && (effective || c.permitted&^c.ambient != 0), nil
}

// setCaps is capset.
func (c *Creds) setCaps(effective, permitted, inheritable CapSet) error {
	switch {
	case !c.effective.has(capSetPCap) && inheritable&^(c.inheritable|c.permitted) != 0,
		inheritable&^(c.inheritable|c.bounding) != 0,
		permitted&^c.permitted != 0,
		effective&^permitted != 0:
		return EPERM
	}
	c.effective, c.permitted, c.inheritable = effective, permitted, inheritable
	c.ambient &= permitted & inheritable
	return nil
}

// capWords checks the version in a capget/capset header and returns the
// process it names and how many 32-bit halves the data has.
func (t *Thread) capWords(hdr uint64) (pid, words int, err error) {
	var h [8]byte
	if err := t.P.MM.CopyIn(hdr, h[:]); err != nil {
		return 0, 0, EFAULT
	}
	switch binary.LittleEndian.Uint32(h[:]) {
	case 0x19980330:
		words = 1
	case 0x20071026, 0x20080522:
		words = 2
	default:
		binary.LittleEndian.PutUint32(h[:], 0x20080522)
		if err := t.P.MM.CopyOut(hdr, h[:4]); err != nil {
			return 0, 0, EFAULT
		}
		return 0, 0, EINVAL
	}
	return int(int32(binary.LittleEndian.Uint32(h[4:]))), words, nil
}

func (t *Thread) sysCapget(hdr, data uint64) uint64 {
	pid, words, err := t.capWords(hdr)
	if err == EINVAL && data == 0 {
		return 0 // asking for the version
	}
	if err != nil {
		return errno(err)
	}
	p := t.P
	if pid < 0 {
		return errno(EINVAL)
	} else if pid != 0 {
		th := p.k.Thread(pid)
		if th == nil {
			return errno(ESRCH)
		}
		p = th.P
	}
	if data == 0 {
		return 0
	}
	c := p.creds()
	b := make([]byte, 12*words)
	for i := 0; i < words; i++ {
		for j, s := range []CapSet{c.effective, c.permitted, c.inheritable} {
			binary.LittleEndian.PutUint32(b[12*i+4*j:], uint32(s>>(32*i)))
		}
	}
	return errno(t.P.MM.CopyOut(data, b))
}

func (t *Thread) sysCapset(hdr, data uint64) uint64 {
	pid, words, err := t.capWords(hdr)
	if err != nil {
		return errno(err)
	}
	if pid != 0 && pid != t.TID && pid != t.P.PID {
		return errno(EPERM)
	}
	b := make([]byte, 12*words)
	if err := t.P.MM.CopyIn(data, b); err != nil {
		return errno(EFAULT)
	}
	var s [3]CapSet
	for i := 0; i < words; i++ {
		for j := range s {
			s[j] |= CapSet(binary.LittleEndian.Uint32(b[12*i+4*j:])) << (32 * i) & allCaps
		}
	}
	t.P.mu.Lock()
	defer t.P.mu.Unlock()
	return errno(t.P.Creds.setCaps(s[0], s[1], s[2]))
}

// prctl handles the operations on capabilities.
func (c *Creds) prctl(op int, a1, a2, a3, a4 uint64) (ret uint64, ok bool) {
	const (
		PR_GET_KEEPCAPS     = 7
		PR_SET_KEEPCAPS     = 8
		PR_CAPBSET_READ     = 23
		PR_CAPBSET_DROP     = 24
		PR_GET_SECUREBITS   = 27
		PR_SET_SECUREBITS   = 28
		PR_SET_NO_NEW_PRIVS = 38
		PR_GET_NO_NEW_PRIVS = 39
		PR_CAP_AMBIENT      = 47

		PR_CAP_AMBIENT_IS_SET    = 1
		PR_CAP_AMBIENT_RAISE     = 2
		PR_CAP_AMBIENT_LOWER     = 3
		PR_CAP_AMBIENT_CLEAR_ALL = 4
	)
	flag := func(b bool) uint64 {
		if b {
			return 1
		}
		return 0
	}
	switch op {
	case PR_GET_KEEPCAPS:
		return flag(c.secure&secKeepCaps != 0), true
	case PR_SET_KEEPCAPS:
		if a1 > 1 {
			return errno(EINVAL), true
		}
		if c.secure&(secKeepCaps<<1) != 0 {
			return errno(EPERM), true
		}
		c.secure &^= secKeepCaps
		c.secure |= uint32(a1) * secKeepCaps
	case PR_CAPBSET_READ:
		if a1 > capLast {
			return errno(EINVAL), true
		}
		return flag(c.bounding.has(int(a1))), true
	case PR_CAPBSET_DROP:
		if !c.effective.has(capSetPCap) {
			return errno(EPERM), true
		}
		if a1 > capLast {
			return errno(EINVAL), true
		}
		c.bounding &^= 1 << a1
	case PR_GET_SECUREBITS:
		return uint64(c.secure), true
	case PR_SET_SECUREBITS:
		locked := uint64(c.secure & secLocks)
		if locked>>1&(uint64(c.secure)^a1) != 0 || locked&^a1 != 0 ||
			a1&^(secBits|secLocks) != 0 || !c.effective.has(capSetPCap) {
			return errno(EPERM), true
		}
		c.secure = uint32(a1)
	case PR_SET_NO_NEW_PRIVS:
		if a1 != 1 || a2 != 0 || a3 != 0 || a4 != 0 {
			return errno(EINVAL), true
		}
		c.noNewPrivs = true
	case PR_GET_NO_NEW_PRIVS:
		if a1 != 0 || a2 != 0 || a3 != 0 || a4 != 0 {
			return errno(EINVAL), true
		}
		return flag(c.noNewPrivs), true
	case PR_CAP_AMBIENT:
		if a1 == PR_CAP_AMBIENT_CLEAR_ALL {
			if a2 != 0 || a3 != 0 || a4 != 0 {
				return errno(EINVAL), true
			}
			c.ambient = 0
			return 0, true
		}
		if a2 > capLast || a3 != 0 || a4 != 0 {
			return errno(EINVAL), true
		}
		switch a1 {
		case PR_CAP_AMBIENT_IS_SET:
			return flag(c.ambient.has(int(a2))), true
		case PR_CAP_AMBIENT_RAISE:
			if !(c.permitted & c.inheritable).has(int(a2)) || c.secure&secNoAmbient != 0 {
				return errno(EPERM), true
			}
			c.ambient |= 1 << a2
		case PR_CAP_AMBIENT_LOWER:
			c.ambient &^= 1 << a2
		default:
			return errno(EINVAL), true
		}
	default:
		return 0, false
	}
	return 0, true
}

// access checks the permission bits of n.
func (c *Creds) access(n *vfs.Inode, want uint32) error {
	if fn := fuseNodeOf(n); fn != nil && !fn.c.defaultPerms {
		// The daemon decides, but for running a file that may not run,
		// as in Linux.
		if want&1 != 0 && n.IsReg() && n.Mode&0o111 == 0 {
			return EACCES
		}
		return nil
	}
	bits := n.Mode & 7
	if n.UID == c.FSUID {
		bits = n.Mode >> 6 & 7
	} else if c.inGroup(n.GID) {
		bits = n.Mode >> 3 & 7
	}
	if bits&want == want {
		return nil
	}
	if want&2 == 0 && (n.IsDir() || want&1 == 0) && c.effective.has(capDACReadSearch) {
		return nil
	}
	if (n.IsDir() || want&1 == 0 || n.Mode&0o111 != 0) && c.effective.has(capDACOverride) {
		return nil
	}
	return EACCES
}

// inGroup reports whether g is one of the groups that count for files.
func (c *Creds) inGroup(g uint32) bool {
	if g == c.FSGID {
		return true
	}
	for _, x := range c.Groups {
		if x == g {
			return true
		}
	}
	return false
}

// owns reports whether the process may change the attributes of n.
func (c *Creds) owns(n *vfs.Inode) bool { return c.FSUID == n.UID || c.effective.has(capFOwner) }

// mayChown checks a change of owner and group; noID leaves one alone.
func (c *Creds) mayChown(n *vfs.Inode, uid, gid uint32) bool {
	if c.effective.has(capChown) {
		return true
	}
	owner := c.FSUID == n.UID
	return (uid == noID || owner && uid == n.UID) &&
		(gid == noID || owner && (gid == n.GID || c.inGroup(gid)))
}

// mayKill reports whether c may send signals to a process with o.
func (c *Creds) mayKill(o *Creds) bool {
	return c.EUID == o.SUID || c.EUID == o.UID || c.UID == o.SUID || c.UID == o.UID || c.effective.has(capKill)
}

// mayInspect reports whether c may look into a process with o: its
// environment, memory map and files.
func (c *Creds) mayInspect(o *Creds) bool {
	return c.FSUID == o.EUID && c.FSUID == o.SUID && c.FSUID == o.UID &&
		c.FSGID == o.EGID && c.FSGID == o.SGID && c.FSGID == o.GID &&
		o.permitted&^c.permitted == 0 || c.effective.has(capSysPtrace)
}

// dropPrivs removes what would let the next program that executes n gain
// privileges, because its owner or content changed.
func dropPrivs(n *vfs.Inode) {
	n.Mode &^= S_ISUID
	if n.Mode&0o010 != 0 {
		n.Mode &^= S_ISGID
	}
	delete(n.Xattr, xattrCapability)
}

// written follows a change of the content of n.
func (t *Thread) written(n *vfs.Inode) {
	if n.Mode&(S_ISUID|S_ISGID) == 0 && n.Xattr == nil {
		return
	}
	if t.capable(capFSetID) {
		delete(n.Xattr, xattrCapability)
	} else if n.Mode&(S_ISUID|S_ISGID) != 0 {
		t.changeMeta(n, func() { dropPrivs(n) })
	} else {
		dropPrivs(n)
	}
}
