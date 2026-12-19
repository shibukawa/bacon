package kernel

import (
	"fmt"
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
	case flags&msRemount != 0:
		if n.FS == nil || n.FS.ReadOnly || flags&msRdonly != 0 {
			k.Unsupported("remount " + p)
			return errno(EPERM)
		}
		return 0
	case flags&msPropagation != 0:
		return 0 // there is only one mount namespace
	case flags&(msBind|msMove) != 0:
		k.Unsupported("mount --bind")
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
		root = k.cgroupDir()
	case "securityfs", "debugfs", "tracefs", "bpf", "mqueue", "hugetlbfs", "configfs":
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
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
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
	for i, m := range k.mounts {
		if m.root == n {
			vfs.Unmount(m.on)
			k.mounts = append(k.mounts[:i:i], k.mounts[i+1:]...)
			return 0
		}
	}
	return errno(EINVAL)
}

// UnmountAll takes away what programs mounted, at the end of the container:
// its files may be used again.
func (k *Kernel) UnmountAll() {
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	for _, m := range k.mounts {
		vfs.Unmount(m.on)
	}
	k.mounts = nil
}

func (k *Kernel) dynMounts() []dynMount {
	k.mountMu.Lock()
	defer k.mountMu.Unlock()
	return append([]dynMount(nil), k.mounts...)
}

var mountEscape = strings.NewReplacer(" ", `\040`, "\t", `\011`, "\n", `\012`, `\`, `\134`)

// dynMountsText has the lines of dynMounts for /proc/mounts.
func (k *Kernel) dynMountsText() string {
	var sb strings.Builder
	for _, m := range k.dynMounts() {
		fmt.Fprintf(&sb, "%s %s %s %s 0 0\n", mountEscape.Replace(m.source), mountEscape.Replace(m.target), m.typ, m.opts)
	}
	return sb.String()
}

// dynMountinfo has them for /proc/PID/mountinfo.
func (k *Kernel) dynMountinfo() string {
	var sb strings.Builder
	for i, m := range k.dynMounts() {
		fmt.Fprintf(&sb, "%d 1 0:%d / %s %s - %s %s %s\n", 100+i, 100+i, mountEscape.Replace(m.target), m.opts, m.typ, mountEscape.Replace(m.source), m.opts[:2])
	}
	return sb.String()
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
	if !t.capable(capSysAdmin) {
		return EROFS, true
	}
	n := k.cgroupNode(false)
	n.Parent = dir
	kids[name] = n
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
	if !t.capable(capSysAdmin) {
		return EROFS, true
	}
	if len(k.cgroups[n]) > 0 {
		return EBUSY, true
	}
	delete(k.cgroups[dir], name)
	delete(k.cgroups, n)
	return nil, true
}

// cgroupNode makes the directory of a cgroup. The caller holds k.cgroupMu.
func (k *Kernel) cgroupNode(root bool) *vfs.Inode {
	files := k.cgroupFiles(root)
	var n *vfs.Inode
	n = dirNode(func() map[string]*vfs.Inode {
		m := files()
		k.cgroupMu.Lock()
		defer k.cgroupMu.Unlock()
		for name, c := range k.cgroups[n] {
			m[name] = c
		}
		return m
	})
	if k.cgroups == nil {
		k.cgroups = map[*vfs.Inode]map[string]*vfs.Inode{}
	}
	k.cgroups[n] = map[string]*vfs.Inode{}
	return n
}

// cgroupDir is /sys/fs/cgroup.
func (k *Kernel) cgroupDir() *vfs.Inode {
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	return k.cgroupNode(true)
}
