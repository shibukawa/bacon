package kernel

import (
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// The container's cgroup (version 2), mounted read-only at /sys/fs/cgroup
// like Docker does with a cgroup namespace of its own: /proc/self/cgroup is
// "0::/" and the root of the mount is the container's cgroup. JVMs, Go
// (GOMAXPROCS from cpu.max), Node and .NET size themselves by it.
//
// memory.max is the container's RAM (docker run -m), which is all that its
// programs can use, also without -m. cpu.max is what docker run --cpus or
// --cpu-quota/--cpu-period asked for, which the threads are throttled to
// (cpumax.go). A cpuset (--cpuset-cpus) is the CPUs that
// sched_getaffinity, so nproc, and Cpus_allowed of /proc/PID/status show;
// as on Linux, /proc/cpuinfo and the CPUs that sysconf of glibc counts stay
// all of them.

// CPULimits are the CPU limits of the container.
type CPULimits struct {
	Quota, Period int64 // cpu.max, µs; Quota <= 0: no limit
	Cpus          []int // the cpuset, ascending; nil: all CPUs
}

// ParseCPUList parses a list of CPUs like "0-3,6" (--cpuset-cpus).
func ParseCPUList(s string) ([]int, error) {
	var out []int
	seen := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return nil, fmt.Errorf("invalid CPU list %q", s)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				return nil, fmt.Errorf("invalid CPU list %q", s)
			}
		}
		if b >= 1024 {
			return nil, fmt.Errorf("invalid CPU list %q", s)
		}
		for c := a; c <= b; c++ {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	sort.Ints(out)
	return out, nil
}

// cpuList formats CPUs as Linux does ("0-3,6").
func cpuList(cpus []int) string {
	var sb strings.Builder
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] == cpus[j]+1 {
			j++
		}
		if sb.Len() > 0 {
			sb.WriteByte(',')
		}
		if i == j {
			fmt.Fprintf(&sb, "%d", cpus[i])
		} else {
			fmt.Fprintf(&sb, "%d-%d", cpus[i], cpus[j])
		}
		i = j + 1
	}
	return sb.String()
}

// allowedCPUs returns the CPUs that the container's threads may run on.
func (k *Kernel) allowedCPUs() []int {
	if cpus := k.cpuLimits().Cpus; len(cpus) > 0 {
		return cpus
	}
	n := runtime.NumCPU()
	all := make([]int, n)
	for i := range all {
		all[i] = i
	}
	return all
}

// Affinity: each thread has the CPUs that sched_setaffinity asked for
// (Thread.affinity, nil: all), inherited by its clones and kept in
// checkpoints. It may run on those that are also in the cpuset; like Linux
// since 6.2 (user_cpus_ptr), a change of the cpuset keeps the request, and
// if none of it is left the thread gets the whole cpuset. Nothing pins the
// threads to host CPUs: the mask is what the programs see.

// cpuMaskBytes is cpumask_size(): enough longs for every CPU.
func cpuMaskBytes() int { return (runtime.NumCPU() + 63) / 64 * 8 }

// cpus returns the CPUs that the thread may run on.
func (t *Thread) cpus() []int {
	all := t.P.k.allowedCPUs()
	want := t.affinity.Load()
	if want == nil {
		return all
	}
	in := intersectCPUs(*want, all)
	if len(in) == 0 {
		return all
	}
	return in
}

// intersectCPUs returns the CPUs in both a and b, which are ascending.
func intersectCPUs(a, b []int) []int {
	var out []int
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i, j = i+1, j+1
		}
	}
	return out
}

// affinityTarget is the thread that sched_[gs]etaffinity is about: the
// caller for pid 0, else the thread with that ID.
func (t *Thread) affinityTarget(pid int) (*Thread, Errno) {
	switch {
	case pid < 0:
		return nil, ESRCH
	case pid == 0:
		return t, 0
	}
	if th := t.P.k.Thread(pid); th != nil && !th.exited.Load() {
		return th, 0
	}
	return nil, ESRCH
}

// sysSchedGetaffinity returns the thread's CPUs as a mask of size bytes at
// most, as long as one of cpuMaskBytes.
func (t *Thread) sysSchedGetaffinity(pid int, size, mask uint64) uint64 {
	if size*8 < uint64(runtime.NumCPU()) || size%8 != 0 {
		return errno(EINVAL)
	}
	th, e := t.affinityTarget(pid)
	if e != 0 {
		return errno(e)
	}
	n := min(size, uint64(cpuMaskBytes()))
	b := make([]byte, n)
	for _, c := range th.cpus() {
		if uint64(c/8) < n {
			b[c/8] |= 1 << (c % 8)
		}
	}
	if err := t.P.MM.CopyOut(mask, b); err != nil {
		return errno(EFAULT)
	}
	return n
}

// sysSchedSetaffinity sets the CPUs that a thread may run on. Like Linux,
// it reads at most cpuMaskBytes of the mask (less is padded with zeros),
// drops CPUs that do not exist and fails with EINVAL if none of the cpuset
// is left. Another user's thread needs CAP_SYS_NICE.
func (t *Thread) sysSchedSetaffinity(pid int, size, mask uint64) uint64 {
	th, e := t.affinityTarget(pid)
	if e != 0 {
		return errno(e)
	}
	b := make([]byte, min(size, uint64(cpuMaskBytes())))
	if err := t.P.MM.CopyIn(mask, b); err != nil {
		return errno(EFAULT)
	}
	if th.P != t.P && !t.capable(capSysNice) {
		me, them := t.P.creds(), th.P.creds()
		if me.EUID != them.EUID && me.EUID != them.UID {
			return errno(EPERM)
		}
	}
	var want []int
	for c := 0; c < runtime.NumCPU() && c/8 < len(b); c++ {
		if b[c/8]&(1<<(c%8)) != 0 {
			want = append(want, c)
		}
	}
	if len(intersectCPUs(want, t.P.k.allowedCPUs())) == 0 {
		return errno(EINVAL)
	}
	th.affinity.Store(&want)
	return 0
}

// cpusAllowed is the Cpus_allowed line of /proc/PID/status: a mask in hex,
// in groups of 32 bits.
func cpusAllowed(cpus []int) string {
	words := make([]uint32, cpus[len(cpus)-1]/32+1)
	for _, c := range cpus {
		words[c/32] |= 1 << (c % 32)
	}
	var parts []string
	for i := len(words) - 1; i >= 0; i-- {
		f := "%08x"
		if i == len(words)-1 {
			f = "%x"
		}
		parts = append(parts, fmt.Sprintf(f, words[i]))
	}
	return strings.Join(parts, ",")
}

var cgroupFS = vfs.NewFS("")

// cgroupMagic is CGROUP2_SUPER_MAGIC, which statfs reports.
const cgroupMagic = 0x63677270

func cgText(s func() string) *vfs.Inode {
	n := vfs.NewInode(cgroupFS, S_IFREG|0o444)
	n.Gen = func() []byte { return []byte(s()) }
	return n
}

// cgroupDir is /sys/fs/cgroup.
func (k *Kernel) cgroupDir() *vfs.Inode {
	val := func(s string) *vfs.Inode { return cgText(func() string { return s + "\n" }) }
	num := func(f func() int64) *vfs.Inode {
		return cgText(func() string { return strconv.FormatInt(f(), 10) + "\n" })
	}
	const pressure = "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	d := vfs.NewInode(cgroupFS, S_IFDIR|0o555)
	d.GenDir = func() map[string]*vfs.Inode {
		page := func(n int) int64 { return int64(n) * 4096 }
		return map[string]*vfs.Inode{
			"cgroup.controllers":     val("cpuset cpu io memory pids"),
			"cgroup.subtree_control": val(""),
			"cgroup.type":            val("domain"),
			"cgroup.procs":           cgText(func() string { return k.cgroupTasks(false) }),
			"cgroup.threads":         cgText(func() string { return k.cgroupTasks(true) }),
			"cgroup.events":          val("populated 1\nfrozen 0"),
			"cgroup.freeze":          val("0"),
			"cgroup.max.depth":       val("max"),
			"cgroup.max.descendants": val("max"),
			"cgroup.stat":            val("nr_descendants 0\nnr_dying_descendants 0"),
			"memory.max":             num(func() int64 { return int64(k.M.Mem.Size) }),
			"memory.high":            val("max"),
			"memory.low":             val("0"),
			"memory.min":             val("0"),
			"memory.current":         num(func() int64 { return page(k.M.Mem.Used()) }),
			"memory.peak":            num(func() int64 { return page(k.M.Mem.Peak()) }),
			"memory.swap.max":        val("0"), // there is no swap
			"memory.swap.current":    val("0"),
			"memory.swap.peak":       val("0"),
			"memory.oom.group":       val("0"),
			"memory.events":          val("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0"),
			"memory.stat":            cgText(k.memoryStat),
			"memory.pressure":        val(strings.TrimSuffix(pressure, "\n")),
			"cpu.max": cgText(func() string {
				l := k.cpuLimits()
				period := l.Period
				if period <= 0 {
					period = 100000
				}
				if l.Quota <= 0 {
					return fmt.Sprintf("max %d\n", period)
				}
				return fmt.Sprintf("%d %d\n", l.Quota, period)
			}),
			"cpu.max.burst":         val("0"),
			"cpu.weight":            val("100"),
			"cpu.weight.nice":       val("0"),
			"cpu.idle":              val("0"),
			"cpu.stat":              cgText(k.cpuStatText),
			"cpu.pressure":          val(strings.TrimSuffix(pressure, "\n")),
			"cpuset.cpus":           cgText(func() string { return cpuList(k.cpuLimits().Cpus) + "\n" }),
			"cpuset.cpus.effective": cgText(func() string { return cpuList(k.allowedCPUs()) + "\n" }),
			"cpuset.cpus.partition": val("member"),
			"cpuset.mems":           val(""),
			"cpuset.mems.effective": val("0"),
			"pids.max": cgText(func() string {
				if n := k.pidsLimit(); n > 0 {
					return strconv.Itoa(n) + "\n"
				}
				return "max\n"
			}),
			"pids.current": num(func() int64 { _, all := k.taskCounts(); return int64(all) }),
			"pids.events":  val("max 0"),
			"io.max":       val(""),
			"io.stat":      val(""),
			"io.weight":    val("default 100"),
			"io.pressure":  val(strings.TrimSuffix(pressure, "\n")),
		}
	}
	return d
}

// cgroupTasks lists the processes or the threads of the container.
func (k *Kernel) cgroupTasks(threads bool) string {
	k.mu.Lock()
	var ids []int
	if threads {
		for id := range k.threads {
			ids = append(ids, id)
		}
	} else {
		for id, p := range k.procs {
			p.mu.Lock()
			if !p.zombie {
				ids = append(ids, id)
			}
			p.mu.Unlock()
		}
	}
	k.mu.Unlock()
	sort.Ints(ids)
	var sb strings.Builder
	for _, id := range ids {
		sb.WriteString(strconv.Itoa(id))
		sb.WriteByte('\n')
	}
	return sb.String()
}

func (k *Kernel) cpuStatText() string {
	used, _ := k.cpuStat()
	periods, throttled, d := k.gov.stat()
	us := func(d time.Duration) int64 { return d.Microseconds() }
	return fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec %d\nnr_periods %d\nnr_throttled %d\nthrottled_usec %d\nnr_bursts 0\nburst_usec 0\n",
		us(used.total()), us(used.user), us(used.sys), periods, throttled, us(d))
}

// memoryStat is memory.stat. Pages are not told apart by use: all count as
// anonymous memory.
func (k *Kernel) memoryStat() string {
	used := uint64(k.M.Mem.Used()) * 4096
	k.mu.Lock()
	var faults uint64
	for _, p := range k.procs {
		faults += p.faults.Load()
	}
	k.mu.Unlock()
	var sb strings.Builder
	for _, kv := range []struct {
		name string
		v    uint64
	}{
		{"anon", used}, {"file", 0}, {"kernel", 0}, {"kernel_stack", 0}, {"pagetables", 0},
		{"sec_pagetables", 0}, {"percpu", 0}, {"sock", 0}, {"vmalloc", 0}, {"shmem", 0},
		{"file_mapped", 0}, {"file_dirty", 0}, {"file_writeback", 0}, {"swapcached", 0},
		{"anon_thp", 0}, {"inactive_anon", 0}, {"active_anon", used}, {"inactive_file", 0},
		{"active_file", 0}, {"unevictable", 0}, {"slab_reclaimable", 0}, {"slab_unreclaimable", 0},
		{"slab", 0}, {"pgfault", faults}, {"pgmajfault", 0},
	} {
		fmt.Fprintf(&sb, "%s %d\n", kv.name, kv.v)
	}
	return sb.String()
}

// procCgroups is /proc/cgroups: the controllers, all on the unified
// hierarchy (0), which tells programs that there is cgroup v2.
func procCgroups() string {
	var sb strings.Builder
	sb.WriteString("#subsys_name\thierarchy\tnum_cgroups\tenabled\n")
	for _, c := range []string{"cpuset", "cpu", "cpuacct", "blkio", "memory", "devices", "freezer",
		"net_cls", "perf_event", "net_prio", "hugetlb", "pids", "rdma", "misc"} {
		fmt.Fprintf(&sb, "%s\t0\t1\t1\n", c)
	}
	return sb.String()
}
