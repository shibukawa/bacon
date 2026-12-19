package kernel

import (
	"crypto/rand"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

func genFileNode(gen func() []byte) *vfs.Inode {
	n := vfs.NewInode(procFS, S_IFREG|0o444)
	n.Gen = gen
	return n
}

func genText(s func() string) *vfs.Inode {
	return genFileNode(func() []byte { return []byte(s()) })
}

func symNode(target func() string) *vfs.Inode {
	n := vfs.NewInode(procFS, S_IFLNK|0o777)
	n.GenLink = target
	return n
}

func dirNode(gen func() map[string]*vfs.Inode) *vfs.Inode {
	n := vfs.NewInode(procFS, S_IFDIR|0o555)
	n.GenDir = gen
	return n
}

var procFS = vfs.NewFS("")

// magicFor returns the inode a /proc/pid/fd/N link resolves to.
func magicFor(f *File) *vfs.Inode {
	if f.Inode != nil && f.Inode.FileRef == nil && (f.Inode.IsReg() || f.Inode.IsDir()) {
		return f.Inode
	}
	st, _ := f.Ops.Stat(f)
	n := vfs.NewInode(procFS, st.Mode)
	if n.Mode == 0 {
		n.Mode = S_IFIFO | 0o600
	}
	n.FileRef = f
	n.Ino = st.Ino
	return n
}

func (k *Kernel) procDir() *vfs.Inode {
	return dirNode(func() map[string]*vfs.Inode {
		m := map[string]*vfs.Inode{}
		self := vfs.NewInode(procFS, S_IFLNK|0o777)
		self.SelfLink = true
		m["self"] = self
		thread := vfs.NewInode(procFS, S_IFLNK|0o777)
		thread.SelfLink, thread.Target = true, "task"
		m["thread-self"] = thread
		m["net"] = symNode(func() string { return "self/net" })
		k.mu.Lock()
		pids := make([]*Process, 0, len(k.procs))
		for _, p := range k.procs {
			pids = append(pids, p)
		}
		k.mu.Unlock()
		for _, p := range pids {
			m[itoa(p.PID)] = k.pidDir(p)
		}
		m["meminfo"] = genText(k.meminfo)
		m["cpuinfo"] = genText(func() string { return cpuinfo(k.M) })
		m["vmstat"] = genText(func() string {
			free := k.M.Mem.Size/mm.PageSize - uint64(k.M.Mem.Used())
			return fmt.Sprintf("nr_free_pages %d\npgpgin 0\npgpgout 0\npswpin 0\npswpout 0\n", free) // no disk, no swap
		})
		m["stat"] = genText(k.procStat)
		m["uptime"] = genText(func() string {
			_, idle := k.cpuStat()
			return fmt.Sprintf("%.2f %.2f\n", k.monoNow().Seconds(), idle.Seconds())
		})
		m["loadavg"] = genText(func() string {
			l := k.loadAvg()
			run, all := k.taskCounts()
			return fmt.Sprintf("%.2f %.2f %.2f %d/%d %d\n", l[0], l[1], l[2], run, all, k.lastID())
		})
		m["version"] = genText(func() string {
			return "Linux version 6.12.0-bacon (bacon@bacon) (gcc) #1 SMP PREEMPT_DYNAMIC\n"
		})
		m["filesystems"] = genText(func() string {
			return "nodev\tsysfs\nnodev\ttmpfs\nnodev\tproc\nnodev\toverlay\nnodev\tdevpts\n"
		})
		m["mounts"] = symNode(func() string { return "self/mounts" })
		m["sys"] = k.procSys()
		if k.snd != nil {
			m["asound"] = dirNode(func() map[string]*vfs.Inode {
				return map[string]*vfs.Inode{"cards": genText(func() string { return sndCards })}
			})
		}
		m["cgroups"] = genText(procCgroups)
		return m
	})
}

func (k *Kernel) procSys() *vfs.Inode {
	val := func(s string) func() string { return func() string { return s + "\n" } }
	entries := map[string]func() string{
		"kernel/hostname":               func() string { return k.Hostname + "\n" },
		"kernel/osrelease":              val("6.12.0-bacon"),
		"kernel/ostype":                 val("Linux"),
		"kernel/pid_max":                val("4194304"),
		"kernel/threads-max":            val("63508"),
		"kernel/ngroups_max":            val("65536"),
		"kernel/cap_last_cap":           val("40"),
		"kernel/randomize_va_space":     val("2"),
		"kernel/overflowuid":            val("65534"),
		"kernel/overflowgid":            val("65534"),
		"kernel/random/uuid":            func() string { return randomUUID() + "\n" },
		"kernel/random/boot_id":         val(k.bootID),
		"kernel/seccomp/actions_avail":  val(seccompActionsAvail),
		"kernel/seccomp/actions_logged": func() string { return k.seccompLogged() + "\n" },
		"vm/overcommit_memory":          val("1"),
		"vm/max_map_count":              val("65530"),
		"fs/file-max":                   val("9223372036854775807"),
		"fs/nr_open":                    val("1048576"),
		"fs/inotify/max_queued_events":  val("16384"),
		"fs/inotify/max_user_instances": val("8192"),
		"fs/inotify/max_user_watches":   val("1048576"),
		"net/core/somaxconn":            val("4096"),
	}
	// The values of docker run --sysctl, also for names that are not here.
	for name, v := range k.Sysctls {
		entries[strings.ReplaceAll(name, ".", "/")] = val(v)
	}
	return sysTree(entries, "")
}

// sysTree makes the directory prefix of /proc/sys from the files by path.
func sysTree(entries map[string]func() string, prefix string) *vfs.Inode {
	return dirNode(func() map[string]*vfs.Inode {
		out := map[string]*vfs.Inode{}
		for p, gen := range entries {
			rest, ok := strings.CutPrefix(p, prefix)
			if !ok || rest == "" {
				continue
			}
			name, _, isDir := strings.Cut(rest, "/")
			if _, done := out[name]; done || name == "" {
				continue
			}
			if isDir {
				out[name] = sysTree(entries, prefix+name+"/")
			} else {
				out[name] = genText(gen)
			}
		}
		return out
	})
}

// randomUUID returns a random (version 4) UUID from the host's CSPRNG.
func randomUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 9562 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (k *Kernel) meminfo() string {
	mem := k.M.Mem
	total := mem.Size / 1024
	free := (mem.Size - uint64(mem.Used())*4096) / 1024
	return fmt.Sprintf("MemTotal:       %8d kB\nMemFree:        %8d kB\nMemAvailable:   %8d kB\nBuffers:               0 kB\nCached:                0 kB\nSwapCached:            0 kB\nSwapTotal:             0 kB\nSwapFree:              0 kB\nShmem:                 0 kB\n", total, free, free)
}

// procStat is /proc/stat. Which host processor ran what is not known, so each
// is shown with an equal share.
func (k *Kernel) procStat() string {
	var sb strings.Builder
	cpu, idle := k.cpuStat()
	n := runtime.NumCPU()
	fmt.Fprintf(&sb, "cpu  %d 0 %d %d 0 0 0 0 0 0\n", ticks(cpu.user), ticks(cpu.sys), ticks(idle))
	for i := range n {
		d := time.Duration(n)
		fmt.Fprintf(&sb, "cpu%d %d 0 %d %d 0 0 0 0 0 0\n", i, ticks(cpu.user/d), ticks(cpu.sys/d), ticks(idle/d))
	}
	run, _ := k.taskCounts()
	fmt.Fprintf(&sb, "intr 0\nctxt 0\nbtime %d\nprocesses %d\nprocs_running %d\nprocs_blocked 0\n", k.bootAt().Unix(), k.lastID(), run)
	return sb.String()
}

// lastID returns the last process or thread id given out.
func (k *Kernel) lastID() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.nextID - 1
}

func (k *Kernel) pidDir(p *Process) *vfs.Inode {
	// guard keeps other users away from what a process has open and in memory.
	guard := func(c vfs.Caller) error {
		t, ok := c.(*Thread)
		if !ok || t.P == p {
			return nil
		}
		o := p.creds()
		if !t.fsCreds().mayInspect(&o) {
			return EACCES
		}
		return nil
	}
	// own gives the nodes of a directory to the user of the process.
	own := func(m map[string]*vfs.Inode) map[string]*vfs.Inode {
		for _, n := range m {
			n.UID, n.GID = p.Creds.EUID, p.Creds.EGID
		}
		return m
	}
	d := dirNode(func() map[string]*vfs.Inode {
		m := map[string]*vfs.Inode{
			"stat":         genText(func() string { return p.statLine(nil) }),
			"status":       genText(func() string { return p.statusText(nil) }),
			"cmdline":      genFileNode(func() []byte { return nulJoin(p.Argv) }),
			"environ":      genFileNode(func() []byte { return nulJoin(p.Envp) }),
			"auxv":         genFileNode(func() []byte { return p.Auxv }),
			"comm":         genText(func() string { return p.Comm + "\n" }),
			"maps":         genText(p.mapsText),
			"smaps":        genText(p.smapsText),
			"smaps_rollup": genText(p.smapsRollup),
			"net":          k.procNet(),
			"mounts":       genText(k.mountsText),
			"mountinfo": genText(func() string {
				return "1 0 0:1 / / rw,relatime - overlay overlay rw\n2 1 0:2 / /proc rw - proc proc rw\n3 1 0:3 / /dev rw - tmpfs tmpfs rw\n" +
					"4 1 0:4 / /sys ro,nosuid,nodev,noexec,relatime - sysfs sysfs ro\n" +
					"5 4 0:5 / /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup ro\n"
			}),
			"cgroup":        genText(func() string { return "0::/\n" }),
			"limits":        genText(p.limitsText),
			"oom_score_adj": genText(func() string { return "0\n" }),
			"oom_score":     genText(func() string { return "0\n" }),
			"loginuid":      genText(func() string { return "4294967295\n" }),
			"statm":         genText(p.statmText),
			"io":            genText(p.ioText),
		}
		exe := symNode(func() string { return p.Exe })
		exe.Magic = func() *vfs.Inode {
			n, err := p.walker().Lookup(p.FS.Root, p.Exe, true)
			if err != nil {
				return nil
			}
			return n
		}
		m["exe"] = exe
		cwd := symNode(func() string { return p.walker().Path(p.cwd()) })
		cwd.Magic = func() *vfs.Inode { return p.cwd() }
		m["cwd"] = cwd
		root := symNode(func() string { return "/" })
		root.Magic = func() *vfs.Inode { return p.FS.Root }
		m["root"] = root
		m["fd"] = dirNode(func() map[string]*vfs.Inode {
			fm := map[string]*vfs.Inode{}
			for fd, f := range p.FDs.List() {
				f := f
				l := symNode(func() string { return f.Path })
				l.Mode = S_IFLNK | 0o700
				l.Magic, l.Guard = func() *vfs.Inode { return magicFor(f) }, guard
				fm[itoa(fd)] = l
			}
			return own(fm)
		})
		m["fdinfo"] = dirNode(func() map[string]*vfs.Inode {
			fm := map[string]*vfs.Inode{}
			for fd, f := range p.FDs.List() {
				f := f
				fm[itoa(fd)] = genText(func() string {
					s := fmt.Sprintf("pos:\t%d\nflags:\t0%o\nmnt_id:\t1\n", f.Off, f.Flags())
					if x, ok := f.Ops.(interface{ fdinfo() string }); ok {
						s += x.fdinfo()
					}
					return s
				})
			}
			return own(fm)
		})
		m["task"] = dirNode(func() map[string]*vfs.Inode {
			tm := map[string]*vfs.Inode{}
			p.mu.Lock()
			for tid, t := range p.threads {
				tm[itoa(tid)] = dirNode(func() map[string]*vfs.Inode {
					return own(map[string]*vfs.Inode{
						"stat":   genText(func() string { return p.statLine(t) }),
						"comm":   genText(func() string { return t.comm() + "\n" }),
						"status": genText(func() string { return p.statusText(t) }),
					})
				})
			}
			p.mu.Unlock()
			return own(tm)
		})
		// All processes of a container share their namespaces; programs
		// compare these links to find out. There is no "user", as on a
		// kernel without user namespaces.
		m["ns"] = dirNode(func() map[string]*vfs.Inode {
			nm := map[string]*vfs.Inode{}
			for i, ns := range []string{"ipc", "mnt", "net", "pid", "uts"} {
				l := symNode(func() string { return fmt.Sprintf("%s:[%d]", ns, 4026532000+i) })
				l.Guard = guard
				nm[ns] = l
			}
			return own(nm)
		})
		for _, name := range []string{"environ", "auxv", "maps", "smaps", "smaps_rollup", "io", "exe", "cwd", "root"} {
			m[name].Guard = guard
		}
		m["environ"].Mode = S_IFREG | 0o400
		m["auxv"].Mode = S_IFREG | 0o400
		m["io"].Mode = S_IFREG | 0o400
		m["fd"].Mode = S_IFDIR | 0o500
		m["fdinfo"].Guard = guard
		return own(m)
	})
	d.UID, d.GID = p.Creds.EUID, p.Creds.EGID
	return d
}

func nulJoin(ss []string) []byte {
	var b []byte
	for _, s := range ss {
		b = append(b, s...)
		b = append(b, 0)
	}
	return b
}

// comm returns the name of the thread.
func (t *Thread) comm() string {
	t.P.mu.Lock()
	defer t.P.mu.Unlock()
	if t.name != "" {
		return t.name
	}
	return t.P.Comm
}

// leader returns the process's first thread, nil if it has ended.
func (p *Process) leader() *Thread {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.threads[p.PID]
}

// state returns the state letter of a thread; nil stands for the first one.
func (p *Process) state(t *Thread) byte {
	if t == nil {
		t = p.leader()
	}
	p.mu.Lock()
	zombie := p.zombie
	p.mu.Unlock()
	switch {
	case zombie:
		return 'Z'
	case p.stoppedFlag.Load():
		return 'T'
	case t != nil && t.cpu.runnable():
		return 'R'
	}
	return 'S'
}

var stateNames = map[byte]string{'R': "running", 'S': "sleeping", 'Z': "zombie", 'T': "stopped"}

// usage returns the memory use, zero if the process has ended.
func (p *Process) usage() mm.Usage {
	p.mu.Lock()
	as, zombie := p.MM, p.zombie
	p.mu.Unlock()
	if zombie || as == nil {
		return mm.Usage{}
	}
	return as.Usage()
}

// statLine is /proc/<pid>/stat, or that of thread t.
func (p *Process) statLine(t *Thread) string {
	ppid, id, name := 0, p.PID, p.Comm
	cpu, kids := p.cpuTimes(), p.childTimes()
	if t != nil {
		id, name, cpu = t.TID, t.comm(), t.cpu.read()
	}
	p.mu.Lock()
	if p.parent != nil {
		ppid = p.parent.PID
	}
	nthreads := len(p.threads)
	p.mu.Unlock()
	ttyNr, tpgid := uint64(0), -1
	if t := p.ctty.Load(); t != nil {
		t.mu.Lock()
		ttyNr, tpgid = t.ino.Rdev, t.fg
		t.mu.Unlock()
	}
	u := p.usage()
	return fmt.Sprintf("%d (%s) %c %d %d %d %d %d 4194560 %d 0 0 0 %d %d %d %d 20 0 %d 0 %d %d %d 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0 0 0 0 0 0 0 0 0\n",
		id, name, p.state(t), ppid, p.PGID, p.SID, ttyNr, tpgid, p.faults.Load(),
		ticks(cpu.user), ticks(cpu.sys), ticks(kids.user), ticks(kids.sys),
		nthreads, ticks(p.start.Sub(p.k.bootAt())), uint64(u.Size)*mm.PageSize, u.RSS)
}

// statmText is /proc/<pid>/statm, in pages.
func (p *Process) statmText() string {
	u := p.usage()
	return fmt.Sprintf("%d %d %d %d 0 %d 0\n", u.Size, u.RSS, u.File+u.Shmem, u.Text, u.Data+u.Stack)
}

// statusText is /proc/<pid>/status, or that of thread t.
func (p *Process) statusText(t *Thread) string {
	ppid, id, name := 0, p.PID, p.Comm
	if t != nil {
		id, name = t.TID, t.comm()
	} else {
		t = p.leader()
	}
	p.mu.Lock()
	if p.parent != nil {
		ppid = p.parent.PID
	}
	nthreads, zombie := len(p.threads), p.zombie
	p.mu.Unlock()
	c := p.creds()
	var sb strings.Builder
	line := func(name, format string, a ...any) { fmt.Fprintf(&sb, name+":\t"+format+"\n", a...) }
	st := p.state(t)
	line("Name", "%s", name)
	line("Umask", "%04o", p.FS.Umask)
	line("State", "%c (%s)", st, stateNames[st])
	line("Tgid", "%d", p.PID)
	line("Ngid", "0")
	line("Pid", "%d", id)
	line("PPid", "%d", ppid)
	line("TracerPid", "0")
	line("Uid", "%d\t%d\t%d\t%d", c.UID, c.EUID, c.SUID, c.FSUID)
	line("Gid", "%d\t%d\t%d\t%d", c.GID, c.EGID, c.SGID, c.FSGID)
	line("FDSize", "64")
	sb.WriteString("Groups:\t")
	for _, g := range c.Groups {
		fmt.Fprintf(&sb, "%d ", g)
	}
	sb.WriteByte('\n')
	if !zombie {
		u := p.usage()
		for _, f := range []struct {
			name  string
			pages int
		}{
			{"VmSize", u.Size}, {"VmHWM", u.Peak}, {"VmRSS", u.RSS},
			{"RssAnon", u.Anon}, {"RssFile", u.File}, {"RssShmem", u.Shmem},
			{"VmData", u.Data}, {"VmStk", u.Stack}, {"VmExe", u.Text}, {"VmSwap", 0},
		} {
			line(f.name, "%8d kB", f.pages*mm.PageSize/1024)
		}
	}
	var pending, blocked, switches uint64
	if t != nil {
		pending, blocked, switches = t.pending.pending(), t.sigmask.Load(), t.cpu.switches()
	}
	ignored, caught := p.Sig.masks()
	line("Threads", "%d", nthreads)
	line("SigQ", "0/63508")
	for _, f := range []struct {
		name string
		mask uint64
	}{
		{"SigPnd", pending}, {"ShdPnd", p.sharedPending.pending()},
		{"SigBlk", blocked}, {"SigIgn", ignored}, {"SigCgt", caught},
		{"CapInh", uint64(c.inheritable)}, {"CapPrm", uint64(c.permitted)}, {"CapEff", uint64(c.effective)},
		{"CapBnd", uint64(c.bounding)}, {"CapAmb", uint64(c.ambient)},
	} {
		line(f.name, "%016x", f.mask)
	}
	nnp := 0
	if c.noNewPrivs {
		nnp = 1
	}
	line("NoNewPrivs", "%d", nnp)
	mode, filters := t.seccompStatus()
	line("Seccomp", "%d", mode)
	line("Seccomp_filters", "%d", filters)
	cpus := p.k.allowedCPUs()
	if t != nil {
		cpus = t.cpus()
	}
	line("Cpus_allowed", "%s", cpusAllowed(cpus))
	line("Cpus_allowed_list", "%s", cpuList(cpus))
	line("voluntary_ctxt_switches", "%d", switches)
	line("nonvoluntary_ctxt_switches", "0")
	return sb.String()
}

// masks returns which signals are ignored and which have a handler.
func (s *SigHand) masks() (ignored, caught uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.act {
		if i >= 64 {
			break
		}
		switch a.Handler {
		case sigDfl:
		case sigIgn:
			ignored |= 1 << i
		default:
			caught |= 1 << i
		}
	}
	return
}

func (p *Process) mapsText() string {
	var sb strings.Builder
	vmas := p.MM.VMAs()
	sort.Slice(vmas, func(i, j int) bool { return vmas[i].Start < vmas[j].Start })
	for _, v := range vmas {
		perm := []byte("---p")
		if v.Prot&mm.PROT_READ != 0 {
			perm[0] = 'r'
		}
		if v.Prot&mm.PROT_WRITE != 0 {
			perm[1] = 'w'
		}
		if v.Prot&mm.PROT_EXEC != 0 {
			perm[2] = 'x'
		}
		if v.Shared != nil {
			perm[3] = 's'
		}
		name := v.Name
		if name == "elf" {
			name = p.Exe
		}
		fmt.Fprintf(&sb, "%08x-%08x %s %08x 00:00 0", v.Start, v.End, perm, v.Off)
		if name != "" {
			fmt.Fprintf(&sb, "                          %s", name)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

func (p *Process) limitsText() string {
	return "Limit                     Soft Limit           Hard Limit           Units     \nMax open files            1048576              1048576              files     \n"
}

func (k *Kernel) mountsText() string {
	root := "rw"
	if k.Root.ReadOnly() {
		root = "ro"
	}
	shm := "65536k"
	if k.ShmSize > 0 {
		shm = strconv.FormatInt(k.ShmSize/1024, 10) + "k"
	}
	text := "overlay / overlay " + root + ",relatime 0 0\nproc /proc proc rw,nosuid,nodev,noexec,relatime 0 0\ntmpfs /dev tmpfs rw,nosuid,size=65536k,mode=755 0 0\ndevpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666 0 0\nsysfs /sys sysfs ro,nosuid,nodev,noexec,relatime 0 0\ncgroup /sys/fs/cgroup cgroup2 ro,nosuid,nodev,noexec,relatime 0 0\ntmpfs /dev/shm tmpfs rw,nosuid,nodev,noexec,relatime,size=" + shm + " 0 0\n"
	for _, p := range slices.Sorted(maps.Keys(k.Tmpfs)) {
		opts := "rw,nosuid,nodev,noexec,relatime"
		if l := k.Tmpfs[p].Limit; l > 0 {
			opts += ",size=" + strconv.FormatInt(l/1024, 10) + "k"
		}
		text += "tmpfs " + p + " tmpfs " + opts + " 0 0\n"
	}
	return text
}

// SetupMounts populates /proc, /dev, /sys and /dev/shm on the root.
func (k *Kernel) SetupMounts() {
	root := k.Root
	ensureDir := func(parent *vfs.Inode, name string) *vfs.Inode {
		if c := parent.Child(name); c != nil && c.IsDir() {
			return c
		}
		parent.RemoveChild(name)
		d := vfs.NewInode(parent.FS, S_IFDIR|0o755)
		parent.SetChild(name, d)
		return d
	}
	// /proc
	procMount := ensureDir(root, "proc")
	k.procRoot = k.procDir()
	vfs.Mount(procMount, k.procRoot)

	// /dev (tmpfs)
	devMount := ensureDir(root, "dev")
	dev := vfs.NewDir(vfs.NewFS(""), 0o755)
	chr := func(name string, major, minor uint32, perm uint32) {
		n := vfs.NewInode(dev.FS, S_IFCHR|perm)
		n.Rdev = vfs.Mkdev(major, minor)
		dev.SetChild(name, n)
	}
	chr("null", 1, 3, 0o666)
	chr("zero", 1, 5, 0o666)
	chr("full", 1, 7, 0o666)
	chr("random", 1, 8, 0o666)
	chr("urandom", 1, 9, 0o666)
	chr("tty", 5, 0, 0o666)
	chr("console", 5, 1, 0o620)
	if k.Audio != AudioNone {
		k.setupAudio(dev)
	}
	link := func(name, target string) {
		n := vfs.NewInode(dev.FS, S_IFLNK|0o777)
		n.Target = target
		dev.SetChild(name, n)
	}
	link("fd", "/proc/self/fd")
	link("stdin", "/proc/self/fd/0")
	link("stdout", "/proc/self/fd/1")
	link("stderr", "/proc/self/fd/2")
	link("ptmx", "pts/ptmx")
	link("core", "/proc/kcore")
	shm := vfs.NewInode(vfs.NewFS(""), S_IFDIR|0o1777)
	shm.FS.Limit, shm.FS.Root = k.ShmSize, shm
	dev.SetChild("shm", shm)
	pts := vfs.NewInode(dev.FS, S_IFDIR|0o755)
	dev.SetChild("pts", pts)
	vfs.Mount(pts, k.ptys.init())
	k.mqRoot = k.mqueueDir()
	dev.SetChild("mqueue", k.mqRoot)
	vfs.Mount(devMount, dev)

	// /sys (mostly empty)
	sysMount := ensureDir(root, "sys")
	sys := vfs.NewDir(vfs.NewFS(""), 0o555)
	for _, d := range []string{"fs", "kernel", "class", "devices", "bus"} {
		sys.SetChild(d, vfs.NewInode(sys.FS, S_IFDIR|0o555))
	}
	k.cgroupRoot = k.cgroupDir()
	sys.Child("fs").SetChild("cgroup", k.cgroupRoot)
	if k.Video {
		k.setupVideo(dev, sys)
	}
	if k.GPU {
		k.setupGPU(dev, sys)
	}
	vfs.Mount(sysMount, sys)

	// /tmp must exist and be sticky.
	if c := root.Child("tmp"); c == nil {
		root.SetChild("tmp", vfs.NewInode(root.FS, S_IFDIR|0o1777))
	}
}

// WriteFile creates or replaces a file in the container (e.g. /etc/hosts).
func (k *Kernel) WriteFile(path string, data []byte, mode uint32) error {
	w := vfs.Walker{Root: k.Root}
	dir, name, child, err := w.LookupParent(k.Root, path)
	if err != nil {
		return err
	}
	if child != nil && child.IsReg() {
		wd, err := child.Writable()
		if err != nil {
			return err
		}
		wd.Truncate(0)
		k.fileTruncated(child, 0)
		n, err := wd.WriteAt(data, 0)
		k.fileWritten(child, data[:n], 0)
		return err
	}
	if child != nil {
		dir.RemoveChild(name)
	}
	n, err := dir.Create(name, S_IFREG|mode, 0, 0)
	if err != nil {
		return err
	}
	wd, err := n.Writable()
	if err != nil {
		return err
	}
	_, err = wd.WriteAt(data, 0)
	return err
}

// sharedObjectFor returns the shared page object for MAP_SHARED file mappings.
func (k *Kernel) sharedObjectFor(f *File) *mm.SharedObject {
	k.sharedMu.Lock()
	defer k.sharedMu.Unlock()
	if k.sharedObjs == nil {
		k.sharedObjs = map[*vfs.Inode]*mm.SharedObject{}
	}
	o, ok := k.sharedObjs[f.Inode]
	if !ok {
		o = mm.NewSharedObject(k.M.Mem, fileReader{f.Inode})
		k.sharedObjs[f.Inode] = o
	}
	if f.Writable() && !o.HasWriter() {
		if w, err := f.Inode.Writable(); err == nil {
			var wrote func(int)
			if !inMemory(w) {
				wrote = k.io.filesWrite.add // by whom is not known
			}
			o.SetWriter(w, wrote)
			k.M.Mem.ImageDisable(f.Inode.Ino) // stores bypass fileWritten
		}
	}
	return o
}

func (p *Process) smapsText() string {
	var sb strings.Builder
	for _, line := range strings.Split(strings.TrimRight(p.mapsText(), NL), NL) {
		var start, end uint64
		fmt.Sscanf(line, "%x-%x", &start, &end)
		kb := (end - start) / 1024
		rss, shared := p.MM.PageStats(start, end)
		priv := rss - shared
		sb.WriteString(line + NL)
		fmt.Fprintf(&sb, "Size:           %8d kB\nKernelPageSize:        4 kB\nMMUPageSize:           4 kB\nRss:            %8d kB\nPss:            %8d kB\nShared_Clean:          0 kB\nShared_Dirty:   %8d kB\nPrivate_Clean:         0 kB\nPrivate_Dirty:  %8d kB\nReferenced:     %8d kB\nAnonymous:      %8d kB\nAnonHugePages:         0 kB\nSwap:                  0 kB\nLocked:                0 kB\nVmFlags: rd wr mr mw me ac\n",
			kb, rss*4, priv*4+shared*2, shared*4, priv*4, rss*4, rss*4)
	}
	return sb.String()
}

// smapsRollup is /proc/<pid>/smaps_rollup: smaps added up.
func (p *Process) smapsRollup() string {
	var rss, shared int
	lo, hi := ^uint64(0), uint64(0)
	for _, v := range p.MM.VMAs() {
		r, s := p.MM.PageStats(v.Start, v.End)
		rss, shared = rss+r, shared+s
		lo, hi = min(lo, v.Start), max(hi, v.End)
	}
	if hi == 0 {
		return ""
	}
	priv := rss - shared
	return fmt.Sprintf("%08x-%08x ---p 00000000 00:00 0                          [rollup]\nRss:            %8d kB\nPss:            %8d kB\nShared_Clean:          0 kB\nShared_Dirty:   %8d kB\nPrivate_Clean:         0 kB\nPrivate_Dirty:  %8d kB\nReferenced:     %8d kB\nAnonymous:      %8d kB\nSwap:                  0 kB\n",
		lo, hi, rss*4, priv*4+shared*2, shared*4, priv*4, rss*4, rss*4)
}

// fileWritten makes mappings see data written to a file. Every path that
// changes file contents must call it (or fileTruncated) afterwards.
func (k *Kernel) fileWritten(n *vfs.Inode, p []byte, off int64) {
	if o := k.sharedObject(n); o != nil {
		o.Update(p, off)
	}
	k.M.Mem.ImageInvalidate(n.Ino, off, int64(len(p)))
}

// fileTruncated makes mappings see a new file size.
func (k *Kernel) fileTruncated(n *vfs.Inode, size int64) {
	if o := k.sharedObject(n); o != nil {
		o.Truncate(size)
	}
	k.M.Mem.ImageInvalidate(n.Ino, size, -1)
}

// sharedObject returns the page cache object of an inode if it is mmapped.
func (k *Kernel) sharedObject(n *vfs.Inode) *mm.SharedObject {
	k.sharedMu.Lock()
	defer k.sharedMu.Unlock()
	return k.sharedObjs[n]
}
