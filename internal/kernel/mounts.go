package kernel

import (
	"net"
	"path"
	"strconv"
	"strings"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// Programs with CAP_SYS_ADMIN (docker run --privileged) can mount a tmpfs and
// the virtual file systems. That is what scripts need that prepare a container
// for a Docker daemon. All processes see the same mounts.

// Flags of mount(2).
const (
	msRdonly      = 1
	msRemount     = 0x20
	msBind        = 0x1000
	msMove        = 0x2000
	msPropagation = 1<<17 | 1<<18 | 1<<19 | 1<<20 // unbindable, private, slave, shared
)

// SetPrivileged sets Privileged and HostDial, before SetupMounts or after a
// restore.
func (k *Kernel) SetPrivileged(dial func(what string, c net.Conn)) {
	k.Privileged, k.HostDial = true, dial
	if k.cgRoot != nil {
		k.cgRoot.FS.ReadOnly = false
	}
}

// dynMount is a mount that a program made.
type dynMount struct {
	source, target, typ, opts string
	on, root                  *vfs.Inode
}

func (t *Thread) sysMount(source, target, fstype, flags, data uint64) uint64 {
	k := t.P.k
	if !t.capable(capSysAdmin) {
		return errno(EPERM)
	}
	p, err := t.str(target)
	if err != nil {
		return errno(err)
	}
	opt := func(addr uint64) string {
		if addr == 0 {
			return ""
		}
		s, _ := t.str(addr)
		return s
	}
	n, err := t.lookupAt(AT_FDCWD, p, true, 0)
	if err != nil {
		return errno(err)
	}
	switch {
	case flags&msRemount != 0 && flags&msBind != 0 && k.Android:
		return 0 // the flags of a bind mount
	case flags&msRemount != 0:
		if n.FS == nil || n.FS.ReadOnly || flags&msRdonly != 0 {
			k.Unsupported("remount " + p)
			return errno(EPERM)
		}
		return 0
	case flags&msPropagation != 0:
		return 0 // there is only one mount namespace
	case flags&msBind != 0 && k.Android:
		// Android's init and apexd (flattened APEXes) need them. Elsewhere
		// they stay refused: ".." in one leads to the source's parent.
		return t.bindMount(opt(source), n)
	case flags&msBind != 0:
		k.Unsupported("mount --bind")
		return errno(EPERM)
	case flags&msMove != 0:
		k.Unsupported("mount --move")
		return errno(EPERM)
	}
	if !n.IsDir() {
		return errno(ENOTDIR)
	}
	if n == n.Parent || n == k.Root {
		return errno(EBUSY)
	}
	typ := opt(fstype)
	var root *vfs.Inode
	switch typ {
	case "tmpfs", "ramfs":
		root = tmpfsRoot(opt(data))
		root.FS.ReadOnly = flags&msRdonly != 0
	case "proc":
		root = k.procDir()
	case "cgroup2":
		// One hierarchy, wherever it is mounted again (Android's init does).
		if root = k.cgRoot; root == nil {
			root = k.cgroupDir()
		}
		root.FS.ReadOnly = flags&msRdonly != 0
	case "bpf":
		root = k.newBpfFS()
	case "securityfs", "debugfs", "tracefs", "mqueue", "hugetlbfs", "configfs":
		root = vfs.NewDir(vfs.NewFS(""), 0o755)
	default:
		k.Unsupported("mount -t " + typ)
		return errno(ENODEV)
	}
	m := dynMount{source: opt(source), target: t.walker().Path(n), typ: typ, opts: "rw,relatime", on: n, root: root}
	if flags&msRdonly != 0 {
		m.opts = "ro,relatime"
	}
	if m.source == "" {
		m.source = "none"
	}
	if ms := t.P.mounts.Load(); ms != nil {
		if n != root {
			ms.Mount(n, root) // seen by its namespace alone
		}
		return 0
	}
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	if n == root {
		// The one cgroup hierarchy mounted again where it is: nothing to
		// mount, or it would be mounted on itself.
		k.mounts = append(k.mounts, m)
		return 0
	}
	if n.Mounted != nil {
		return errno(EBUSY) // another thread was faster
	}
	vfs.Mount(n, root)
	k.mounts = append(k.mounts, m)
	return 0
}

// tmpfsRoot makes a tmpfs with the options that concern its root.
func tmpfsRoot(opts string) *vfs.Inode {
	root := vfs.NewDir(vfs.NewFS(""), 0o1777)
	for _, o := range strings.Split(opts, ",") {
		name, v, _ := strings.Cut(o, "=")
		base := 10
		if name == "mode" {
			base = 8
		}
		n, err := strconv.ParseUint(v, base, 32)
		if err != nil {
			continue
		}
		switch name {
		case "mode":
			root.Mode = S_IFDIR | uint32(n)&0o7777
		case "uid":
			root.UID = uint32(n)
		case "gid":
			root.GID = uint32(n)
		}
	}
	return root
}

// bindMount makes the directory or file src visible at n too. What is
// mounted below src is seen there as well (MS_REC or not).
func (t *Thread) bindMount(src string, n *vfs.Inode) uint64 {
	k := t.P.k
	from, err := t.lookupAt(AT_FDCWD, src, true, 0)
	if err != nil {
		return errno(err)
	}
	from = vfs.Crossed(from)
	if from.IsDir() != n.IsDir() {
		return errno(ENOTDIR)
	}
	if ms := t.P.mounts.Load(); ms != nil {
		if from != n {
			ms.Bind(n, from)
		}
		return 0
	}
	m := dynMount{source: src, target: t.walker().Path(n), typ: "none", opts: "rw,relatime", on: n, root: from}
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	if from != n && from != vfs.Crossed(n) { // onto itself: a mount point, nothing to see
		vfs.Bind(n, from)
	}
	k.mounts = append(k.mounts, m)
	return 0
}

func (t *Thread) sysUmount(target uint64) uint64 {
	k := t.P.k
	if !t.capable(capSysAdmin) {
		return errno(EPERM)
	}
	p, err := t.str(target)
	if err != nil {
		return errno(err)
	}
	n, err := t.lookupAt(AT_FDCWD, p, true, 0)
	if err != nil {
		return errno(err)
	}
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	if ms := t.P.mounts.Load(); ms != nil {
		// Its own namespace: what it mounted, or one of all it hides.
		if !ms.Unmount(n, func(root *vfs.Inode) *vfs.Inode {
			for _, m := range k.mounts {
				if m.root == root {
					return m.on
				}
			}
			return nil
		}) {
			return errno(EINVAL)
		}
		return 0
	}
	at := path.Clean(p) // n is what is mounted, which may be bound in several places
	match := -1
	for i, m := range k.mounts {
		if m.root == n && (match < 0 || m.target == at) {
			match = i // a directory bound in several places: the one named
		}
	}
	for i, m := range k.mounts {
		if i == match {
			vfs.Unmount(m.on)
			k.mounts = append(k.mounts[:i:i], k.mounts[i+1:]...)
			return 0
		}
	}
	return errno(EINVAL)
}

// UnmountAll takes away what programs mounted, at the end of the container:
// its files may be used again. /proc, /dev and /sys of SetupMounts go too, or
// the root file system, which outlives the kernel, would keep it and all it
// holds (tmpfs: Android's /data) after a stop.
func (k *Kernel) UnmountAll() {
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	for _, m := range k.mounts {
		vfs.Unmount(m.on)
	}
	k.mounts = nil
	for _, n := range k.ownMounts {
		vfs.Unmount(n)
	}
	k.ownMounts = nil
}

// ownMount records a mount point of SetupMounts for UnmountAll.
func (k *Kernel) ownMount(n *vfs.Inode) {
	k.mountMu.Lock()
	k.ownMounts = append(k.ownMounts, n)
	k.mountMu.Unlock()
}

func (k *Kernel) dynMounts() []dynMount {
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	return append([]dynMount(nil), k.mounts...)
}

// cgroupMkdir makes a cgroup below dir, which is one itself; ok is false if it
// is not. The groups only exist: nothing is accounted to them or limited.
// Systems that run containers want to make some.
func (t *Thread) cgroupMkdir(dir *vfs.Inode, name string) (err error, ok bool) {
	k := t.P.k
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	kids, ok := k.cgroups[dir]
	if !ok {
		return nil, false
	}
	if dir.ReadOnly() {
		return EROFS, true
	}
	if err := t.access(dir, 3); err != nil {
		return err, true // write and search, as for any directory
	}
	if kids[name] != nil {
		return EEXIST, true
	}
	c := t.fsCreds()
	n := k.cgroupNode(dir.FS, false, c.FSUID, c.FSGID)
	n.Parent = dir
	kids[name] = n
	if k.cgParent == nil {
		k.cgParent = map[*vfs.Inode]*vfs.Inode{}
	}
	k.cgParent[n] = dir
	return nil, true
}

// cgroupRmdir removes one.
func (t *Thread) cgroupRmdir(dir *vfs.Inode, name string) (err error, ok bool) {
	k := t.P.k
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	n := k.cgroups[dir][name]
	if n == nil {
		return nil, false
	}
	if dir.ReadOnly() {
		return EROFS, true
	}
	if err := t.access(dir, 3); err != nil {
		return err, true
	}
	if len(k.cgroups[n]) > 0 || len(k.cgroupMembers(n, false)) > 0 {
		return EBUSY, true
	}
	delete(k.cgroups[dir], name)
	delete(k.cgroups, n)
	delete(k.cgParent, n)
	for p, g := range k.cgMember {
		if g == n { // ended processes
			delete(k.cgMember, p)
		}
	}
	return nil, true
}
