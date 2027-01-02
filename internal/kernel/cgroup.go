package kernel

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

// /sys/fs/cgroup as a container sees it on a host with cgroup v2: the root of
// its own namespace, read-only. Runtimes (Go, the JVM, .NET, Node.js) size
// their heaps and thread pools by it.

const cgroupMount = "/sys/fs/cgroup"

func (k *Kernel) cgroupDir() *vfs.Inode {
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	fs := vfs.NewFS("")
	fs.ReadOnly = !k.Privileged
	d := k.cgroupNode(fs, true, 0, 0)
	d.Parent = d
	return d
}

// cgroupNode makes the directory of a cgroup: of the root, which has all
// processes, or of one that a program made below it (cgroupMkdir). The caller
// holds k.cgroupMu.
// A cgroup made by mkdir is its maker's, its files too (Linux:
// cgroup_kn_set_ugid): Android's system_server makes those of apps.
func (k *Kernel) cgroupNode(fs *vfs.FS, root bool, uid, gid uint32) *vfs.Inode {
	d := vfs.NewInode(fs, S_IFDIR|0o755)
	if root {
		d.Mode = S_IFDIR | 0o555
	}
	files := k.cgroupFiles(fs, root, d)
	d.UID, d.GID = uid, gid
	for _, f := range files {
		f.UID, f.GID = uid, gid
	}
	d.GenDir = func() map[string]*vfs.Inode {
		k.cgroupMu.Lock()
		defer k.cgroupMu.Unlock()
		m := maps.Clone(files)
		maps.Copy(m, k.cgroups[d])
		return m
	}
	if k.cgroups == nil {
		k.cgroups = map[*vfs.Inode]map[string]*vfs.Inode{}
	}
	k.cgroups[d] = map[string]*vfs.Inode{}
	return d
}

func (k *Kernel) cgroupFiles(fs *vfs.FS, root bool, d *vfs.Inode) map[string]*vfs.Inode {
	text := func(s string) func() string { return func() string { return s + "\n" } }
	num := func(f func() uint64) func() string { return func() string { return fmt.Sprintln(f()) } }
	// orMax shows the limit that f picks; 0: none.
	orMax := func(f func(l Limits) uint64) func() string {
		return func() string {
			if v := f(k.limits()); v > 0 {
				return fmt.Sprintln(v)
			}
			return "max\n"
		}
	}
	mem := k.M.Mem
	inUse := func() uint64 { return uint64(mem.Used()) * mm.PageSize }
	files := map[string]func() string{
		"cgroup.controllers":     text("cpuset cpu io memory pids"),
		"cgroup.subtree_control": func() string { return "\n" },
		"cgroup.type":            text("domain"),
		"cgroup.procs":           func() string { return k.idList(false) },
		"cgroup.threads":         func() string { return k.idList(true) },
		"cgroup.events":          text("populated 1\nfrozen 0"),
		"cgroup.freeze":          text("0"),
		"cgroup.stat":            text("nr_descendants 0\nnr_dying_descendants 0"),
		"cgroup.max.depth":       text("max"),
		"cgroup.max.descendants": text("max"),

		"cpu.max": func() string {
			l := k.limits()
			quota := "max"
			if l.CPUQuota > 0 {
				quota = fmt.Sprint(l.CPUQuota)
			}
			return fmt.Sprintf("%s %d\n", quota, l.period())
		},
		"cpu.max.burst":   text("0"),
		"cpu.weight":      text("100"),
		"cpu.weight.nice": text("0"),
		"cpu.idle":        text("0"),
		"cpu.stat":        k.cpuStatText,

		"cpuset.cpus": func() string {
			if k.limits().Cpus == 0 {
				return "\n"
			}
			return cpuList(k.cpuset()) + "\n"
		},
		"cpuset.cpus.effective": func() string { return cpuList(k.cpuset()) + "\n" },
		"cpuset.mems":           func() string { return "\n" },
		"cpuset.cpus.partition": text("member"),
		"cpuset.mems.effective": text("0"),
		"memory.max":            orMax(func(l Limits) uint64 { return min(l.Memory, mem.Size) }),
		"memory.high":           text("max"),
		"memory.low":            text("0"),
		"memory.min":            text("0"),
		"memory.current":        num(inUse),
		"memory.peak":           num(func() uint64 { k.memPeak.raise(inUse()); return k.memPeak.Load() }),
		"memory.swap.max":       text("0"),
		"memory.swap.current":   text("0"),
		"memory.swap.peak":      text("0"),
		"memory.oom.group":      text("0"),
		"memory.stat":           k.memoryStatText,
		"memory.events": func() string {
			n := k.oomKills.Load()
			return fmt.Sprintf("low 0\nhigh 0\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\n", n, n, n)
		},

		"pids.max":     orMax(func(l Limits) uint64 { return uint64(max(l.Pids, 0)) }),
		"pids.current": num(func() uint64 { _, n := k.taskCounts(); return uint64(n) }),
		"pids.events": func() string {
			k.mu.Lock()
			defer k.mu.Unlock()
			return fmt.Sprintf("max %d\n", k.pidsMax)
		},
		"io.max":    func() string { return "" },
		"io.stat":   func() string { return "" },
		"io.weight": text("default 100"),
	}
	for _, r := range []string{"cpu", "memory", "io"} {
		files[r+".pressure"] = text("some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0")
	}
	if !root {
		files["cgroup.procs"] = func() string { return k.cgroupList(d, false) }
		files["cgroup.threads"] = func() string { return k.cgroupList(d, true) }
	}
	out := make(map[string]*vfs.Inode, len(files))
	for name, f := range files {
		n := vfs.NewInode(fs, S_IFREG|0o444)
		n.Gen = func() []byte { return []byte(f()) }
		out[name] = n
	}
	if !root {
		n := vfs.NewInode(fs, S_IFREG|0o444)
		n.Dev = selinuxOpener(func() FileOps { return k.newCgroupEvents(d) })
		out["cgroup.events"] = n
	}
	// Processes move by writing their pids; cgroup.kill ends all of them.
	for _, name := range []string{"cgroup.procs", "cgroup.threads", "cgroup.kill"} {
		get := files[name]
		if get == nil {
			get = func() string { return "" }
		}
		n := vfs.NewInode(fs, S_IFREG|0o644)
		if name == "cgroup.kill" {
			n.Mode = S_IFREG | 0o200
		}
		n.Dev = selinuxOpener(func() FileOps {
			return &textFile{get: get, set: func(v string) error { return k.cgroupWrite(d, root, name, v) }}
		})
		out[name] = n
	}
	return out
}

// cgroupNames are the files of cgroupDir, sorted, without the cgroups below.
func cgroupNames(root *vfs.Inode) []string {
	if root == nil {
		return nil
	}
	names := slices.DeleteFunc(root.Names(), func(name string) bool {
		n := root.Child(name)
		return n == nil || n.IsDir()
	})
	slices.Sort(names)
	return names
}

// procCgroups is /proc/cgroups as with cgroup v2: every controller in
// hierarchy 0, enabled. The JVM up to 17 looks there before it uses the
// cgroup.
func (k *Kernel) procCgroups() string {
	var sb strings.Builder
	sb.WriteString("#subsys_name\thierarchy\tnum_cgroups\tenabled\n")
	for _, c := range []string{"cpuset", "cpu", "cpuacct", "blkio", "memory", "devices", "freezer", "net_cls", "perf_event", "net_prio", "hugetlb", "pids", "rdma", "misc"} {
		fmt.Fprintf(&sb, "%s\t0\t1\t1\n", c)
	}
	return sb.String()
}

// idList is cgroup.procs or cgroup.threads.
func (k *Kernel) idList(threads bool) string {
	k.mu.Lock()
	var ids []int
	if threads {
		for id := range k.threads {
			ids = append(ids, id)
		}
	} else {
		for id, p := range k.procs {
			if !p.zombieNow() {
				ids = append(ids, id)
			}
		}
	}
	k.mu.Unlock()
	slices.Sort(ids)
	var sb strings.Builder
	for _, id := range ids {
		fmt.Fprintln(&sb, id)
	}
	return sb.String()
}

func (p *Process) zombieNow() bool {
	select {
	case <-p.Done:
		return true
	default:
		return false
	}
}

func (k *Kernel) memoryStatText() string {
	var u mm.Usage
	k.mu.Lock()
	ps := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		ps = append(ps, p)
	}
	k.mu.Unlock()
	faults := uint64(0)
	for _, p := range ps {
		if p.mmShared {
			continue
		}
		v := p.usage()
		u.Anon, u.Shmem = u.Anon+v.Anon, max(u.Shmem, v.Shmem)
		faults += p.faults.Load()
	}
	used := uint64(k.M.Mem.Used())
	anon := min(uint64(u.Anon), used)
	shmem := min(uint64(u.Shmem), used-anon)
	file := used - anon
	var sb strings.Builder
	for _, l := range []struct {
		name  string
		pages uint64
	}{
		{"anon", anon}, {"file", file}, {"kernel", 0}, {"kernel_stack", 0}, {"pagetables", 0}, {"sock", 0},
		{"shmem", shmem}, {"file_mapped", file}, {"file_dirty", 0}, {"file_writeback", 0},
		{"inactive_anon", 0}, {"active_anon", anon}, {"inactive_file", file - shmem}, {"active_file", 0},
		{"unevictable", 0}, {"slab_reclaimable", 0}, {"slab_unreclaimable", 0}, {"slab", 0},
	} {
		fmt.Fprintf(&sb, "%s %d\n", l.name, l.pages*mm.PageSize)
	}
	fmt.Fprintf(&sb, "pgfault %d\npgmajfault 0\n", faults)
	return sb.String()
}

func (k *Kernel) cpuStatText() string {
	c := k.cpuTimes()
	periods, times, d := k.throttle.stat()
	return fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec %d\nnr_periods %d\nnr_throttled %d\nthrottled_usec %d\nnr_bursts 0\nburst_usec 0\n",
		c.total().Microseconds(), c.user.Microseconds(), c.sys.Microseconds(), periods, times, d.Microseconds())
}

// limitsText is /proc/<pid>/limits.
func (p *Process) limitsText() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%-25s %-20s %-20s %-10s\n", "Limit", "Soft Limit", "Hard Limit", "Units")
	for _, l := range []struct {
		res         int
		name, units string
	}{
		{0, "Max cpu time", "seconds"}, {1, "Max file size", "bytes"}, {2, "Max data size", "bytes"},
		{3, "Max stack size", "bytes"}, {4, "Max core file size", "bytes"}, {5, "Max resident set", "bytes"},
		{6, "Max processes", "processes"}, {7, "Max open files", "files"}, {8, "Max locked memory", "bytes"},
		{9, "Max address space", "bytes"}, {10, "Max file locks", "locks"}, {11, "Max pending signals", "signals"},
		{12, "Max msgqueue size", "bytes"}, {13, "Max nice priority", ""}, {14, "Max realtime priority", ""},
		{15, "Max realtime timeout", "us"},
	} {
		v := p.rlimit(l.res)
		show := func(n uint64) string {
			if n == rlimInfinity {
				return "unlimited"
			}
			return fmt.Sprint(n)
		}
		fmt.Fprintf(&sb, "%-25s %-20s %-20s %-10s\n", l.name, show(v[0]), show(v[1]), l.units)
	}
	return sb.String()
}

// cgroupOf is the cgroup a process is in: nil for the root.
func (k *Kernel) cgroupOf(p *Process) *vfs.Inode {
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	return k.cgMember[p]
}

// cgroupJoin puts a new process where its parent is.
func (k *Kernel) cgroupJoin(child, parent *Process) {
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	if g := k.cgMember[parent]; g != nil {
		if k.cgMember == nil {
			k.cgMember = map[*Process]*vfs.Inode{}
		}
		k.cgMember[child] = g
	}
}

// cgroupMembers are the live processes in d (nil: the root) and, with
// below, in the cgroups under it. The caller holds k.cgroupMu.
func (k *Kernel) cgroupMembers(d *vfs.Inode, below bool) []*Process {
	counts := func(g *vfs.Inode) bool {
		if g == d || below && d == nil {
			return true
		}
		for below && g != nil {
			if g = k.cgParent[g]; g == d {
				return true
			}
		}
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []*Process
	for _, p := range k.procs {
		if !p.zombieNow() && counts(k.cgMember[p]) {
			out = append(out, p)
		}
	}
	return out
}

// cgroupList is cgroup.procs or cgroup.threads of a cgroup made below the
// root: its processes, or their threads.
func (k *Kernel) cgroupList(d *vfs.Inode, threads bool) string {
	k.cgroupMu.Lock()
	ps := k.cgroupMembers(d, false)
	k.cgroupMu.Unlock()
	var ids []int
	for _, p := range ps {
		if !threads {
			ids = append(ids, p.PID)
			continue
		}
		p.mu.Lock()
		for tid := range p.threads {
			ids = append(ids, tid)
		}
		p.mu.Unlock()
	}
	slices.Sort(ids)
	var sb strings.Builder
	for _, id := range ids {
		fmt.Fprintln(&sb, id)
	}
	return sb.String()
}

func (k *Kernel) cgroupPopulated(d *vfs.Inode) bool {
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	return len(k.cgroupMembers(d, true)) > 0
}

// cgroupWrite moves a process (by pid, 0 for the writer, or a thread's
// process) into d, or with cgroup.kill ends all processes in d and below.
func (k *Kernel) cgroupWrite(d *vfs.Inode, root bool, name, v string) error {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return EINVAL
	}
	if !k.Android {
		// Elsewhere the groups only exist, as they did: Docker in a
		// container moves its init into one, then removes it.
		return nil
	}
	if root {
		d = nil
	}
	if name == "cgroup.kill" {
		if n != 1 {
			return EINVAL
		}
		k.cgroupMu.Lock()
		ps := k.cgroupMembers(d, true)
		k.cgroupMu.Unlock()
		for _, p := range ps {
			p.signal(SigInfo{Signo: SIGKILL, Code: SI_KERNEL})
		}
		return nil
	}
	var p *Process
	k.mu.Lock()
	if t := k.threads[n]; t != nil {
		p = t.P
	}
	k.mu.Unlock()
	if p == nil {
		return ESRCH
	}
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	if k.cgMember == nil {
		k.cgMember = map[*Process]*vfs.Inode{}
	}
	if d == nil {
		delete(k.cgMember, p)
	} else {
		k.cgMember[p] = d
	}
	k.cgroupChanged()
	return nil
}

// cgroupPath is the path of a process's cgroup below the root, for
// /proc/PID/cgroup.
func (k *Kernel) cgroupPath(p *Process) string {
	k.cgroupMu.Lock()
	defer k.cgroupMu.Unlock()
	var parts []string
	for g := k.cgMember[p]; g != nil && k.cgParent[g] != nil; g = k.cgParent[g] {
		for name, c := range k.cgroups[k.cgParent[g]] {
			if c == g {
				parts = append(parts, name)
				break
			}
		}
	}
	slices.Reverse(parts)
	return "/" + strings.Join(parts, "/")
}

// cgroupEvents is cgroup.events of a cgroup below the root. As on Linux, a
// poll for POLLPRI returns when it changed since it was last read: Android's
// libprocessgroup waits so for the processes it killed to be gone, before it
// removes their cgroup, and else waited for its timeout (2.2 s), for each
// service at shutdown.
type cgroupEvents struct {
	textFile
	k    *Kernel
	seen atomic.Uint64 // k.cgroupGen when last read
}

func (k *Kernel) newCgroupEvents(d *vfs.Inode) *cgroupEvents {
	f := &cgroupEvents{k: k}
	f.seen.Store(k.cgroupGen.Load())
	f.get = func() string {
		f.seen.Store(k.cgroupGen.Load()) // before looking: a change after it is seen again
		if k.cgroupPopulated(d) {
			return "populated 1\nfrozen 0\n"
		}
		return "populated 0\nfrozen 0\n"
	}
	return f
}

func (f *cgroupEvents) Readiness(mask uint32) uint32 {
	r := mask & (POLLIN | POLLOUT)
	if f.k.cgroupGen.Load() != f.seen.Load() {
		r |= mask & POLLPRI
	}
	return r
}

func (f *cgroupEvents) Queue() *WaitQueue { return &f.k.cgroupQ }

// cgroupChanged tells cgroup.events that processes left or moved.
func (k *Kernel) cgroupChanged() {
	k.cgroupGen.Add(1)
	k.cgroupQ.NotifyMask(POLLPRI)
}
