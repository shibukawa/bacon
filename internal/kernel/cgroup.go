package kernel

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/shibukawa/bacon/internal/vfs"
)

// The container's cgroup, as Docker gives it with cgroup v2: the root of a
// cgroup2 file system at /sys/fs/cgroup, read-only, where the container's
// processes are. Language runtimes size themselves by it: the JVM, Go
// (GOMAXPROCS), .NET and Node read cpu.max and memory.max.
//
// The limits are the container's own: memory.max is the RAM of the VM, the
// CPUs of cpu.max are what --cpus gives (the container gets as many virtual
// processors, so no more threads compute at once), and pids.max is kept by
// clone.

// Limits are the resource limits of a container. Zero is no limit.
type Limits struct {
	Memory    uint64 // bytes (docker run -m)
	CPUQuota  int64  // µs of CPU time per CPUPeriod (--cpus, --cpu-quota)
	CPUPeriod int64  // µs; 100000 if 0
	Pids      int64  // tasks: processes and threads (--pids-limit)
}

// cgroupControllers are those of cgroup.controllers and /proc/cgroups.
var cgroupControllers = []string{"cpuset", "cpu", "io", "memory", "hugetlb", "pids", "rdma", "misc"}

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

func (l Limits) period() int64 {
	if l.CPUPeriod > 0 {
		return l.CPUPeriod
	}
	return 100000
}

// cgroupFiles returns what makes the files of a cgroup: of /sys/fs/cgroup
// (root), which has all processes, or of one below it.
func (k *Kernel) cgroupFiles(root bool) func() map[string]*vfs.Inode {
	var peak atomic.Uint64
	memCurrent := func() uint64 {
		used := uint64(k.M.Mem.Used()) * 4096
		for {
			p := peak.Load()
			if used <= p || peak.CompareAndSwap(p, used) {
				return used
			}
		}
	}
	val := func(f func() string) *vfs.Inode { return genText(func() string { return f() + "\n" }) }
	maxOr := func(n uint64) string {
		if n == 0 {
			return "max"
		}
		return fmt.Sprint(n)
	}
	tasks := func(threads bool) string {
		if !root {
			return ""
		}
		return k.cgroupTasks(threads)
	}
	return func() map[string]*vfs.Inode {
		lim := k.Limits
		cpus := runtime.NumCPU()
		return map[string]*vfs.Inode{
			"cgroup.controllers":     val(func() string { return strings.Join(cgroupControllers, " ") }),
			"cgroup.subtree_control": val(func() string { return "" }),
			"cgroup.type":            val(func() string { return "domain" }),
			"cgroup.events":          genText(func() string { return "populated 1\nfrozen 0\n" }),
			"cgroup.max.depth":       val(func() string { return "max" }),
			"cgroup.max.descendants": val(func() string { return "max" }),
			"cgroup.procs":           genText(func() string { return tasks(false) }),
			"cgroup.threads":         genText(func() string { return tasks(true) }),
			"cpu.max": val(func() string {
				if lim.CPUQuota <= 0 {
					return fmt.Sprintf("max %d", lim.period())
				}
				return fmt.Sprintf("%d %d", lim.CPUQuota, lim.period())
			}),
			"cpu.weight": val(func() string { return "100" }),
			"cpu.stat": genText(func() string {
				c := k.cpuTimes()
				return fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec %d\nnr_periods 0\nnr_throttled 0\nthrottled_usec 0\n",
					c.total().Microseconds(), c.user.Microseconds(), c.sys.Microseconds())
			}),
			"cpuset.cpus.effective": val(func() string { return fmt.Sprintf("0-%d", cpus-1) }),
			"cpuset.mems.effective": val(func() string { return "0" }),
			"memory.max":            val(func() string { return maxOr(lim.Memory) }),
			"memory.high":           val(func() string { return "max" }),
			"memory.low":            val(func() string { return "0" }),
			"memory.min":            val(func() string { return "0" }),
			"memory.current":        val(func() string { return fmt.Sprint(memCurrent()) }),
			"memory.peak":           val(func() string { memCurrent(); return fmt.Sprint(peak.Load()) }),
			"memory.swap.max":       val(func() string { return "0" }),
			"memory.swap.current":   val(func() string { return "0" }),
			"memory.events":         genText(func() string { return "low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n" }),
			"memory.stat": genText(func() string {
				used := memCurrent()
				return fmt.Sprintf("anon %d\nfile 0\nkernel 0\nkernel_stack 0\nsock 0\nshmem 0\nfile_mapped 0\nfile_dirty 0\nfile_writeback 0\ninactive_anon 0\nactive_anon %d\ninactive_file 0\nactive_file 0\nunevictable 0\n", used, used)
			}),
			"pids.max": val(func() string { return maxOr(uint64(max(lim.Pids, 0))) }),
			"pids.current": val(func() string {
				k.mu.Lock()
				defer k.mu.Unlock()
				return fmt.Sprint(len(k.threads))
			}),
			"pids.peak": val(func() string {
				k.mu.Lock()
				defer k.mu.Unlock()
				return fmt.Sprint(len(k.threads))
			}),
			"io.stat": genText(func() string { return "" }),
			"io.max":  genText(func() string { return "" }),
		}
	}
}

// cgroupTasks lists the processes, or with threads the threads, one per
// line.
func (k *Kernel) cgroupTasks(threads bool) string {
	k.mu.Lock()
	var ids []int
	if threads {
		for id := range k.threads {
			ids = append(ids, id)
		}
	} else {
		for id, p := range k.procs {
			if !p.exiting {
				ids = append(ids, id)
			}
		}
	}
	k.mu.Unlock()
	sort.Ints(ids)
	var sb strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&sb, "%d\n", id)
	}
	return sb.String()
}

// pidsFull reports whether the container may start no more tasks.
func (k *Kernel) pidsFull() bool {
	if k.Limits.Pids <= 0 {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return int64(len(k.threads)) >= k.Limits.Pids
}

// The lines of /sys and /sys/fs/cgroup in /proc/mounts and mountinfo.
const (
	cgroupMounts    = "cgroup2 /sys/fs/cgroup cgroup2 ro,nosuid,nodev,noexec,relatime,nsdelegate,memory_recursiveprot 0 0\n"
	cgroupMountinfo = "5 4 0:5 / /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup2 rw,nsdelegate,memory_recursiveprot\n"
	sysMountinfo    = "4 1 0:4 / /sys ro,nosuid,nodev,noexec,relatime - sysfs sysfs ro\n"
)
