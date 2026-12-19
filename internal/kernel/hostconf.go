package kernel

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/shibukawa/bacon/internal/vfs"
)

// HostConf has settings of docker run that programs see in /proc.
type HostConf struct {
	ShmSize      uint64            // size of /dev/shm that programs see; 0: 64 MB
	ReadOnlyRoot bool              // only how the root appears; vfs.FS.ReadOnly makes it so
	Sysctls      map[string]string // by name ("net.core.somaxconn")
	Mounts       []MountInfo       // besides those of every container
}

// MountInfo describes a mount for /proc/mounts.
type MountInfo struct {
	Source, Target, Type, Options string
}

// DefaultShmSize is the size of /dev/shm without HostConf.ShmSize, as in
// Docker.
const DefaultShmSize = 64 << 20

const tmpfsMagic = 0x01021994

func (k *Kernel) shmSize() uint64 {
	if k.Conf.ShmSize > 0 {
		return k.Conf.ShmSize
	}
	return DefaultShmSize
}

var mountEscape = strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`)

// mountInfos are all mounts, for /proc/mounts and mountinfo.
func (k *Kernel) mountInfos() []MountInfo {
	root := "rw,relatime"
	if k.Conf.ReadOnlyRoot {
		root = "ro,relatime"
	}
	sys := "ro"
	if k.Privileged {
		sys = "rw"
	}
	out := append([]MountInfo{
		{"overlay", "/", "overlay", root},
		{"proc", "/proc", "proc", "rw,nosuid,nodev,noexec,relatime"},
		{"tmpfs", "/dev", "tmpfs", "rw,nosuid,size=65536k,mode=755"},
		{"devpts", "/dev/pts", "devpts", "rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666"},
		{"sysfs", "/sys", "sysfs", sys + ",nosuid,nodev,noexec,relatime"},
		{"tmpfs", "/dev/shm", "tmpfs", fmt.Sprintf("rw,nosuid,nodev,noexec,relatime,size=%dk", k.shmSize()/1024)},
		{"cgroup", cgroupMount, "cgroup2", sys + ",nosuid,nodev,noexec,relatime"},
	}, k.Conf.Mounts...)
	for _, m := range k.dynMounts() {
		out = append(out, MountInfo{m.source, m.target, m.typ, m.opts})
	}
	return out
}

func (k *Kernel) mountsText() string {
	var sb strings.Builder
	for _, m := range k.mountInfos() {
		fmt.Fprintf(&sb, "%s %s %s %s 0 0\n", mountEscape.Replace(m.Source), mountEscape.Replace(m.Target), m.Type, m.Options)
	}
	return sb.String()
}

func (k *Kernel) mountinfoText() string {
	var sb strings.Builder
	for i, m := range k.mountInfos() {
		parent := 1
		if i == 0 {
			parent = 0
		}
		rw, _, _ := strings.Cut(m.Options, ",")
		fmt.Fprintf(&sb, "%d %d 0:%d / %s %s - %s %s %s\n", i+1, parent, i+1, mountEscape.Replace(m.Target), m.Options, m.Type, mountEscape.Replace(m.Source), rw)
	}
	return sb.String()
}

// withSysctls puts HostConf.Sysctls over the directory base, whose names in
// sysctl start with prefix.
func (k *Kernel) withSysctls(base *vfs.Inode, prefix string) *vfs.Inode {
	if len(k.Conf.Sysctls) == 0 {
		return base
	}
	return dirNode(func() map[string]*vfs.Inode {
		var m map[string]*vfs.Inode
		if base != nil && base.GenDir != nil {
			m = base.GenDir()
		} else {
			m = map[string]*vfs.Inode{}
		}
		names := make([]string, 0, len(k.Conf.Sysctls))
		for n := range k.Conf.Sysctls {
			names = append(names, n)
		}
		sort.Strings(names)
		done := map[string]bool{}
		for _, n := range names {
			rest, ok := strings.CutPrefix(n, prefix)
			if !ok {
				continue
			}
			first, _, dir := strings.Cut(rest, ".")
			switch {
			case !dir:
				v := k.Conf.Sysctls[n]
				m[first] = genText(func() string { return v + "\n" })
			case !done[first]:
				done[first] = true
				m[first] = k.withSysctls(m[first], prefix+first+".")
			}
		}
		return m
	})
}

// shmBlocks is the size of the file system of n if that is /dev/shm.
func (k *Kernel) shmBlocks(n *vfs.Inode) (blocks uint64, ok bool) {
	if n == nil || k.shmFS == nil || n.FS != k.shmFS {
		return 0, false
	}
	return k.shmSize() / 4096, true
}

// dnsServers answer queries for names outside the container network.
func (n *NetConfig) dnsServers() []netip.Addr {
	if len(n.DNS) > 0 {
		return n.DNS
	}
	return DNSServers
}

var rlimitNames = map[string]int{
	"cpu": 0, "fsize": 1, "data": 2, "stack": 3, "core": 4, "rss": 5, "nproc": 6, "nofile": 7,
	"memlock": 8, "as": 9, "locks": 10, "sigpending": 11, "msgqueue": 12, "nice": 13, "rtprio": 14, "rttime": 15,
}

// RlimitNumber returns the resource of setrlimit with a name as in docker run
// --ulimit ("nofile").
func RlimitNumber(name string) (int, bool) {
	n, ok := rlimitNames[name]
	return n, ok
}
