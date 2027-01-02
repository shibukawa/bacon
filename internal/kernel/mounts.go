package kernel

import (
	"net"
	"path"
	"strconv"
	"strings"
	"time"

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
	on, root                  *vfs.Inode // root is mounted on on (on.Mounted)
	// bind is a mount --bind: root is a file or directory of another
	// place. noop is a directory bound on itself, which changes nothing in
	// the tree: on is the entry.
	bind, noop bool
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
	entry := t.entry()
	switch {
	case flags&msRemount != 0 && flags&msBind != 0 && k.Android:
		return 0 // the flags of a bind mount
	case flags&msRemount != 0 && flags&msBind != 0:
		// remount,bind changes the flags of one mount, not of its file
		// system. There are no mounts apart from their file systems here,
		// so a bind mount cannot become read-only alone.
		if flags&msRdonly != 0 && !n.ReadOnly() {
			k.Unsupported("mount -o remount,bind,ro " + p)
			return errno(EPERM)
		}
		return 0
	case flags&msRemount != 0:
		return t.remount(n, p, flags)
	case flags&msPropagation != 0:
		return 0 // there is only one mount namespace
	case flags&msBind != 0:
		return t.bindMount(opt(source), n, entry)
	case flags&msMove != 0:
		return t.moveMount(opt(source), n)
	}
	if !n.IsDir() {
		return errno(ENOTDIR)
	}
	if n == n.Parent || n == k.Root {
		return errno(EBUSY)
	}
	typ := opt(fstype)
	var root *vfs.Inode
	var fc *fuseConn
	switch typ {
	case "tmpfs", "ramfs":
		if k.Android && path.Clean(p) == "/data" && entry != nil {
			return t.androidData(n, entry, opt(source), opt(data))
		}
		root = tmpfsRoot(opt(data), k.M.Mem.Size)
		root.FS.ReadOnly = flags&msRdonly != 0
	case "proc":
		root = k.procDir()
	case "cgroup2":
		// One hierarchy, wherever it is mounted again (Android's init does).
		if root = k.cgRoot; root == nil {
			root = k.cgroupDir()
		}
		root.FS.ReadOnly = flags&msRdonly != 0
	case "ext4", "erofs":
		// Read-only, whatever was asked: apexd asks so.
		if root, err = t.blockFS(opt(source)); err != nil {
			return errno(err)
		}
		flags |= msRdonly
	case "cgroup":
		if !k.Android {
			k.Unsupported("mount -t cgroup")
			return errno(ENODEV)
		}
		root = cgroupV1Root()
	case "bpf":
		root = k.newBpfFS()
	case "securityfs", "debugfs", "tracefs", "mqueue", "hugetlbfs", "configfs":
		root = vfs.NewDir(vfs.NewFS(""), 0o755)
	default:
		if (typ == "fuse" || strings.HasPrefix(typ, "fuse.")) && k.hasFuse() {
			if root, fc, err = t.fuseMount(opt(data)); err != nil {
				return errno(err)
			}
			root.FS.ReadOnly = flags&msRdonly != 0
			break
		}
		k.Unsupported("mount -t " + typ)
		return errno(ENODEV)
	}
	m := dynMount{source: opt(source), target: t.walker().Path(n), typ: typ, opts: "rw,relatime", on: n, root: root}
	if flags&msRdonly != 0 {
		m.opts = "ro,relatime"
	}
	if fc != nil {
		m.opts = fuseMountOpts(flags, fc)
	}
	if m.source == "" {
		m.source = "none"
	}
	if ms := t.localMounts(m.target); ms != nil {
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
		if fc != nil {
			fc.abort()
		}
		return errno(EBUSY) // another thread was faster
	}
	vfs.Mount(n, root)
	k.mounts = append(k.mounts, m)
	return 0
}

// entry is the inode of the directory entry that the last lookup ended at,
// before what is mounted on it; nil if there is none ("/", "..").
func (t *Thread) entry() *vfs.Inode {
	if t.at.dir == nil {
		return nil
	}
	return t.at.dir.Child(t.at.name)
}

// bindMount shows source at n (mount --bind; with MS_REC the same, as the
// mounts below source are part of its tree here). MS_RDONLY is ignored, as
// Linux does: read-only takes a remount.
func (t *Thread) bindMount(source string, n, entry *vfs.Inode) uint64 {
	k := t.P.k
	src, err := t.lookupAt(AT_FDCWD, source, true, 0)
	if err != nil {
		return errno(err)
	}
	if src.IsDir() != n.IsDir() {
		return errno(ENOTDIR)
	}
	if ms := t.localMounts(t.walker().Path(n)); ms != nil {
		if src != n {
			ms.Bind(n, src) // seen by its namespace alone
		}
		return 0
	}
	if n == k.Root || n == n.Parent || entry == nil {
		return errno(EBUSY)
	}
	m := dynMount{source: source, target: t.walker().Path(n), typ: k.fsType(src), opts: "rw,relatime", on: n, root: src, bind: true}
	if src.ReadOnly() {
		m.opts = "ro,relatime"
	}
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	if n.Mounted != nil {
		return errno(EBUSY) // another thread was faster
	}
	if src == n { // mount --bind /x /x: a mount, and the same tree
		m.noop, m.on = true, entry
	} else {
		vfs.Bind(n, src)
	}
	k.mounts = append(k.mounts, m)
	return 0
}

// moveMount moves the mount at source to n (MS_MOVE).
func (t *Thread) moveMount(source string, n *vfs.Inode) uint64 {
	k := t.P.k
	if t.localMounts(t.walker().Path(n)) != nil {
		k.Unsupported("mount --move in a mount namespace of its own")
		return errno(EPERM)
	}
	root, err := t.lookupAt(AT_FDCWD, source, true, 0)
	if err != nil {
		return errno(err)
	}
	from := t.entry()
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	i := k.findMount(from, root)
	if i < 0 {
		return errno(EINVAL)
	}
	m := &k.mounts[i]
	if root.IsDir() != n.IsDir() {
		return errno(ENOTDIR)
	}
	for d := n; d != nil; d = d.Parent { // not below itself
		if d == root {
			return errno(ELOOP)
		}
		if d == d.Parent {
			break
		}
	}
	if n.Mounted != nil {
		return errno(EBUSY)
	}
	if !m.noop {
		vfs.Unmount(m.on)
	}
	m.on, m.noop = n, false
	if m.bind {
		vfs.Bind(n, root)
	} else {
		vfs.Mount(n, root)
	}
	m.target = t.walker().Path(n)
	return 0
}

// findMount returns the index in k.mounts of the mount that a lookup found
// as root at entry, or -1. k.mountMu is held.
func (k *Kernel) findMount(entry, root *vfs.Inode) int {
	if entry == nil {
		return -1
	}
	on := vfs.Mountpoint(entry)
	for i := len(k.mounts) - 1; i >= 0; i-- {
		m := k.mounts[i]
		if m.root == root && (m.on == on && !m.noop || m.noop && m.on == entry) {
			return i
		}
	}
	return -1
}

// fsType is the file system type that /proc/mounts gives a bind mount of n:
// that of the mount it is in.
func (k *Kernel) fsType(n *vfs.Inode) string {
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	for _, m := range k.mounts {
		if !m.bind && m.root.FS == n.FS {
			return m.typ
		}
	}
	switch {
	case n.FS == k.Root.FS:
		_, typ := k.rootFS()
		return typ
	case n.FS == procFS:
		return "proc"
	}
	return "none"
}

// remount changes a mount between read-write and read-only (mount -o
// remount,ro): those that programs made, whose file system is theirs alone.
// Others take a remount that changes nothing.
func (t *Thread) remount(n *vfs.Inode, path string, flags uint64) uint64 {
	k := t.P.k
	ro := flags&msRdonly != 0
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	for i := range k.mounts {
		m := &k.mounts[i]
		if m.root != n || m.root.FS == nil || m.bind { // a bind mount's file system is another mount's too
			continue
		}
		m.root.FS.ReadOnly = ro
		rest, _ := strings.CutPrefix(strings.TrimPrefix(m.opts, "ro"), "rw")
		m.opts = map[bool]string{true: "ro", false: "rw"}[ro] + rest
		return 0
	}
	if n.FS == nil || n.FS.ReadOnly != ro {
		k.Unsupported("remount " + path)
		return errno(EPERM)
	}
	return 0
}

// tmpfsSize reads the size= of tmpfs: bytes, with k, m, g or % of mem.
func tmpfsSize(v string, mem uint64) (int64, bool) {
	mult := uint64(1)
	if v == "" {
		return 0, false
	}
	switch v[len(v)-1] {
	case 'k', 'K':
		mult = 1 << 10
	case 'm', 'M':
		mult = 1 << 20
	case 'g', 'G':
		mult = 1 << 30
	case '%':
		n, err := strconv.ParseUint(v[:len(v)-1], 10, 32)
		return int64(mem / 100 * n), err == nil
	}
	if mult != 1 {
		v = v[:len(v)-1]
	}
	n, err := strconv.ParseUint(v, 10, 63)
	return int64(n * mult), err == nil && n*mult/mult == n
}

// tmpfsRoot makes a tmpfs with the options that concern its root. Its size
// is size= (or nr_blocks=), else half the memory, as on Linux; size=0 has
// none.
func tmpfsRoot(opts string, mem uint64) *vfs.Inode {
	root := vfs.NewDir(vfs.NewFS(""), 0o1777)
	root.FS.Root = root
	root.FS.Limit = int64(mem / 2)
	for _, o := range strings.Split(opts, ",") {
		name, v, _ := strings.Cut(o, "=")
		switch name {
		case "size":
			if n, ok := tmpfsSize(v, mem); ok {
				root.FS.Limit = n
			}
		case "nr_blocks":
			if n, ok := tmpfsSize(v, mem); ok {
				root.FS.Limit = n * 4096
			}
		}
	}
	tmpfsOwner(opts, root)
	return root
}

// tmpfsOwner gives root the mode, uid and gid that the options of a tmpfs
// mount say; what they do not say stays.
func tmpfsOwner(opts string, root *vfs.Inode) {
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
}

// androidData mounts Android's /data, which its fstab says is a tmpfs
// (fstab.bacon: there are no block devices), as the directory that is there:
// in the container's writable layer, or a volume mounted at /data. What
// Android keeps in /data (the apps installed, accounts, settings, compiled
// code) so survives a stop as on a device, rm starts afresh, and the files
// are the host's instead of bacon's memory. The directory takes the mode
// and owner of the mount's options, as a tmpfs would have them; the mount
// changes nothing else in the tree (noop, as mount --bind /data /data).
func (t *Thread) androidData(n, entry *vfs.Inode, source, opts string) uint64 {
	k := t.P.k
	if !n.IsDir() {
		return errno(ENOTDIR)
	}
	if n.ReadOnly() {
		return errno(EROFS)
	}
	if source == "" {
		source = "none"
	}
	t.changeMeta(n, func() {
		tmpfsOwner(opts, n)
		n.Ctime = time.Now()
	})
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	for _, m := range k.mounts {
		if m.noop && m.on == entry {
			return errno(EBUSY)
		}
	}
	k.mounts = append(k.mounts, dynMount{source: source, target: "/data", typ: "tmpfs", opts: "rw,relatime", on: entry, root: n, noop: true})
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
	entry := t.entry()
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	if ms := t.localMounts(p); ms != nil {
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
		if c := fuseRoot(n); c != nil && c.ns == ms {
			c.abort() // the mount of the connection
		}
		return 0
	}
	i := k.findMount(entry, n)
	if i < 0 {
		return errno(EINVAL)
	}
	m := k.mounts[i]
	if !m.noop {
		vfs.Unmount(m.on)
	}
	k.mounts = append(k.mounts[:i:i], k.mounts[i+1:]...)
	if c := fuseRoot(m.root); c != nil && !m.bind && c.ns == nil {
		// Its daemon's reads end with ENODEV, what waits for it with
		// ENOTCONN, as in Linux, which sends no DESTROY for fuse (only
		// for fuseblk): libfuse calls the daemon's destroy itself.
		c.abort()
	}
	return 0
}

// UnmountAll takes away what programs mounted, at the end of the container:
// its files may be used again. /proc, /dev and /sys of SetupMounts go too, or
// the root file system, which outlives the kernel, would keep it and all it
// holds (its tmpfs mounts) after a stop.
func (k *Kernel) UnmountAll() {
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	for i := len(k.mounts) - 1; i >= 0; i-- {
		m := k.mounts[i]
		if !m.noop {
			vfs.Unmount(m.on)
		}
		if c := fuseRoot(m.root); c != nil && !m.bind {
			c.abort()
		}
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

// rootFS is what /proc/mounts says the root is: overlayfs, as with Docker,
// but for Android a device's root (/dev/root, ext4). Android 16 and later
// remount each overlayfs mount at boot (overlay_remounter, for adb remount):
// init aborted on the root, which cannot be unmounted.
func (k *Kernel) rootFS() (source, typ string) {
	if k.Android {
		return "/dev/root", "ext4"
	}
	return "overlay", "overlay"
}

// cgroupV1Root is a hierarchy of cgroup v1 (Android's blkio, cpu and cpuset
// in /dev): directories and files that programs make and write, which
// control nothing. Android 16 and later stop setting up cgroups at the
// first controller that does not mount (the hierarchy of cgroup v2 under
// /sys/fs/cgroup/system with it), and then start no service.
func cgroupV1Root() *vfs.Inode {
	root := vfs.NewDir(vfs.NewFS(""), 0o755)
	root.FS.Root = root
	root.FS.Limit = 1 << 20
	for _, name := range []string{"tasks", "cgroup.procs"} {
		root.SetChild(name, vfs.NewInode(root.FS, S_IFREG|0o644))
	}
	return root
}

// localMounts is the namespace that a mount at target is of, nil for all:
// the process's own, but in the shared namespaces of Android's init (see
// unshare) only under /apex and /linkerconfig, which init makes private,
// as each has its APEXes and linker configuration (bootstrap, default).
func (t *Thread) localMounts(target string) *vfs.Mounts {
	ms := t.P.mounts.Load()
	if ms == nil || !ms.Shared {
		return ms
	}
	target = path.Clean(target)
	for _, d := range []string{"/apex", "/linkerconfig"} {
		if target == d || strings.HasPrefix(target, d+"/") {
			return ms
		}
	}
	return nil
}
