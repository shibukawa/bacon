package kernel

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"hash/fnv"
	"runtime"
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

// magicFor returns the inode a /proc/pid/fd/N link resolves to. That of an
// O_PATH descriptor is the file's, whatever it is: bionic's fchmod of one
// (EBADF, as on Linux) falls back to chmod of /proc/self/fd/N, as init does
// for the sockets it makes (/dev/socket/property_service, 0666).
func magicFor(f *File) *vfs.Inode {
	if f.Inode != nil && f.Inode.FileRef == nil && (f.Inode.IsReg() || f.Inode.IsDir() || f.Flags()&O_PATH != 0) {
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
	n := dirNode(func() map[string]*vfs.Inode {
		m := k.procFiles()
		k.mu.Lock()
		pids := make([]*Process, 0, len(k.procs))
		for _, p := range k.procs {
			pids = append(pids, p)
		}
		k.mu.Unlock()
		for _, p := range pids {
			m[itoa(p.PID)] = k.pidDir(p)
		}
		return m
	})
	n.GenLookup = func(name string) (*vfs.Inode, bool) {
		if pid, err := strconv.Atoi(name); err == nil && name == itoa(pid) {
			p := k.Process(pid)
			if p == nil {
				return nil, true
			}
			return k.pidDir(p), true
		}
		return k.procFiles()[name], true
	}
	return n
}

// procFiles are the entries of /proc other than the processes'.
func (k *Kernel) procFiles() map[string]*vfs.Inode {
	m := map[string]*vfs.Inode{}
	self := vfs.NewInode(procFS, S_IFLNK|0o777)
	self.SelfLink = true
	m["self"] = self
	thread := vfs.NewInode(procFS, S_IFLNK|0o777)
	thread.SelfLink, thread.Target = true, "task"
	m["thread-self"] = thread
	m["net"] = symNode(func() string { return "self/net" })
	m["meminfo"] = genText(k.meminfo)
	m["cpuinfo"] = genText(func() string { return cpuinfo(k.M) })
	m["vmstat"] = genText(k.vmstat)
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
		return "Linux version " + k.release() + " (bacon@bacon) (gcc) #1 SMP PREEMPT_DYNAMIC\n"
	})
	m["config.gz"] = genFileNode(kconfigGz) // Android's is below
	m["cmdline"] = genText(func() string { return "console=hvc0 rw\n" })
	m["filesystems"] = genText(func() string {
		fs := "nodev\tsysfs\nnodev\ttmpfs\nnodev\tproc\nnodev\toverlay\nnodev\tdevpts\nnodev\tcgroup2\nnodev\tmqueue\n"
		if k.Android {
			fs += "nodev\tselinuxfs\nnodev\tbinder\n"
		}
		if k.hasFuse() {
			fs += "nodev\tfuse\n"
		}
		return fs
	})
	m["mounts"] = symNode(func() string { return "self/mounts" })
	m["sys"] = k.withSysctls(k.procSys(), "")
	if k.Android {
		m["pressure"] = k.pressureDir()
		m["zoneinfo"] = genText(k.zoneinfo)
		// The boot parameters of Android (androidboot.*), from the
		// image as vendor_boot would bring them.
		m["bootconfig"] = genFileNode(func() []byte {
			b, _ := k.readFile("/bootconfig")
			b = k.micBootconfig(mediaBootconfig(k.gpuBootconfig(b), hostCodecs()))
			if k.TimeZone != "" {
				b = withBootParam(b, "androidboot.bacon.timezone", k.TimeZone)
			}
			return b
		})
		m["config.gz"] = genFileNode(k.kernelConfig)
	}
	if k.snd != nil {
		m["asound"] = dirNode(func() map[string]*vfs.Inode {
			return map[string]*vfs.Inode{"cards": genText(func() string { return sndCards })}
		})
	}
	m["cgroups"] = genText(k.procCgroups)
	m["locks"] = genText(k.procLocks)
	return m
}

func (k *Kernel) procSys() *vfs.Inode {
	val := func(s string) *vfs.Inode { return genText(func() string { return s + "\n" }) }
	return dirNode(func() map[string]*vfs.Inode {
		return map[string]*vfs.Inode{
			"kernel": dirNode(func() map[string]*vfs.Inode {
				return map[string]*vfs.Inode{
					"hostname":           genText(func() string { return k.Hostname + "\n" }),
					"osrelease":          val(k.release()),
					"ostype":             val("Linux"),
					"pid_max":            val("4194304"),
					"tainted":            val("0"),
					"threads-max":        val("63508"),
					"ngroups_max":        val("65536"),
					"cap_last_cap":       val("40"),
					"randomize_va_space": val("2"),
					"overflowuid":        val("65534"),
					"overflowgid":        val("65534"),
					"seccomp": dirNode(func() map[string]*vfs.Inode {
						return map[string]*vfs.Inode{
							"actions_avail":  val("kill_process kill_thread trap errno trace log allow"),
							"actions_logged": val("kill_process kill_thread trap errno user_notif trace log"),
						}
					}),
					"random": dirNode(func() map[string]*vfs.Inode {
						return map[string]*vfs.Inode{
							"uuid":    genText(func() string { return randomUUID() + "\n" }),
							"boot_id": val(k.bootID),
						}
					}),
				}
			}),
			"vm": dirNode(func() map[string]*vfs.Inode {
				return map[string]*vfs.Inode{
					"overcommit_memory": val("1"),
					"max_map_count":     val("65530"),
				}
			}),
			"fs": dirNode(func() map[string]*vfs.Inode {
				return map[string]*vfs.Inode{
					"file-max": val("9223372036854775807"),
					"nr_open":  val("1048576"),
					"pipe-max-size": func() *vfs.Inode {
						n := genText(func() string { return itoa(k.pipeMaxSize()) + "\n" })
						n.Mode = S_IFREG | 0o644
						n.Put = k.setPipeMaxSize
						return n
					}(),
					"aio-max-nr":       val(itoa(aioMaxNr)),
					"aio-nr":           genText(func() string { return strconv.FormatInt(aioNr.Load(), 10) + "\n" }),
					"lease-break-time": val("45"),
					"inotify": dirNode(func() map[string]*vfs.Inode {
						return map[string]*vfs.Inode{
							"max_queued_events":  val("16384"),
							"max_user_instances": val("8192"),
							"max_user_watches":   val("1048576"),
						}
					}),
				}
			}),
			"net": dirNode(func() map[string]*vfs.Inode {
				return map[string]*vfs.Inode{
					"core": dirNode(func() map[string]*vfs.Inode {
						return map[string]*vfs.Inode{"somaxconn": val("4096")}
					}),
				}
			}),
		}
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

// meminfo is /proc/meminfo. Cached is the page cache of image files, which
// can be reclaimed (vm.PhysMem.ReclaimCache): it counts as available.
func (k *Kernel) meminfo() string {
	mem := k.M.Mem
	const kb = mm.PageSize / 1024
	pages := mem.Size / mm.PageSize
	free := freePages(mem.Size, mem.Used())
	cached := min(uint64(mem.Pressure().CachePages), pages-free)
	anon := pages - free - cached
	return fmt.Sprintf(`MemTotal:       %8d kB
MemFree:        %8d kB
MemAvailable:   %8d kB
Buffers:               0 kB
Cached:         %8d kB
SwapCached:            0 kB
Active:         %8d kB
Inactive:       %8d kB
Active(anon):   %8d kB
Inactive(anon):        0 kB
Active(file):          0 kB
Inactive(file): %8d kB
Unevictable:           0 kB
SwapTotal:             0 kB
SwapFree:              0 kB
Shmem:                 0 kB
`, pages*kb, free*kb, (free+cached)*kb, cached*kb, anon*kb, cached*kb, anon*kb, cached*kb)
}

// vmstat is /proc/vmstat: free and file pages, and the counters of reclaim
// that lmkd looks at. There is no disk and no swap.
func (k *Kernel) vmstat() string {
	mem := k.M.Mem
	pages := mem.Size / mm.PageSize
	free := freePages(mem.Size, mem.Used())
	p := mem.Pressure()
	file := min(uint64(p.CachePages), pages-free)
	return fmt.Sprintf(`nr_free_pages %d
nr_inactive_anon 0
nr_active_anon %d
nr_inactive_file %d
nr_active_file 0
workingset_refault %d
workingset_refault_anon 0
workingset_refault_file %d
pgpgin 0
pgpgout 0
pswpin 0
pswpout 0
pgsteal_kswapd %d
pgsteal_direct %d
pgscan_kswapd %d
pgscan_direct %d
pgscan_direct_throttle 0
pgrefill 0
`, free, pages-free-file, file, p.Refaults, p.Refaults, p.StealKswapd, p.StealDirect, p.ScanKswapd, p.ScanDirect)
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
	// files are those of the process, or of its thread t.
	files := func(t *Thread) map[string]*vfs.Inode {
		comm := func() string { return p.Comm + "\n" }
		if t != nil {
			comm = func() string { return t.comm() + "\n" }
		}
		m := map[string]*vfs.Inode{
			"stat":          genText(func() string { return p.statLine(t) }),
			"status":        genText(func() string { return p.statusText(t) }),
			"cmdline":       genFileNode(p.cmdline),
			"environ":       genFileNode(func() []byte { return nulJoin(p.Envp) }),
			"auxv":          genFileNode(func() []byte { return p.auxv }),
			"mem":           p.memNode(),
			"comm":          genText(comm),
			"maps":          genText(p.mapsText),
			"smaps":         genText(p.smapsText),
			"smaps_rollup":  genText(p.smapsRollup),
			"net":           k.procNet(),
			"mounts":        genText(k.mountsText),
			"mountinfo":     genText(k.mountinfoText),
			"cgroup":        genText(func() string { return "0::" + k.cgroupPath(p) + "\n" }),
			"limits":        genText(p.limitsText),
			"oom_score_adj": p.oomScoreAdjNode(),
			"timerslack_ns": genText(func() string {
				p.mu.Lock()
				m := p.threads[p.PID]
				p.mu.Unlock()
				if m == nil {
					return "50000\n"
				}
				return strconv.FormatUint(m.slack(), 10) + "\n"
			}),
			"oom_score": genText(func() string { return "0\n" }),
			"loginuid":  genText(func() string { return "4294967295\n" }),
			"statm":     genText(p.statmText),
			"io":        genText(p.ioText),
		}
		if k.Android {
			m["attr"] = p.attrDir()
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
		cwd := symNode(func() string { return p.cwdPath(p.walker()) })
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
					if i, ok := f.Ops.(interface{ fdinfo() string }); ok {
						s += i.fdinfo()
					}
					return s
				})
			}
			return own(fm)
		})
		// All processes of a container share their namespaces; programs
		// compare these links to find out. There is no "user", as on a
		// kernel without user namespaces.
		m["ns"] = dirNode(func() map[string]*vfs.Inode {
			nm := map[string]*vfs.Inode{}
			for _, ns := range nsTypes {
				l := k.nsLink(p, ns.name)
				l.Guard = guard
				nm[ns.name] = l
			}
			return own(nm)
		})
		for _, name := range []string{"environ", "auxv", "mem", "maps", "smaps", "smaps_rollup", "io", "exe", "cwd", "root"} {
			m[name].Guard = guard
		}
		m["environ"].Mode = S_IFREG | 0o400
		m["auxv"].Mode = S_IFREG | 0o400
		m["io"].Mode = S_IFREG | 0o400
		m["fd"].Mode = S_IFDIR | 0o500
		m["fdinfo"].Guard = guard
		return own(m)
	}
	d := dirNode(func() map[string]*vfs.Inode {
		m := files(nil)
		m["task"] = dirNode(func() map[string]*vfs.Inode {
			tm := map[string]*vfs.Inode{}
			p.mu.Lock()
			for tid, t := range p.threads {
				td := dirNode(func() map[string]*vfs.Inode { return stableInos(files(t), tid) })
				td.Ino = procIno(tid, "")
				tm[itoa(tid)] = td
			}
			p.mu.Unlock()
			return own(tm)
		})
		m["task"].UID, m["task"].GID = p.Creds.EUID, p.Creds.EGID
		return stableInos(m, p.PID)
	})
	d.UID, d.GID = p.Creds.EUID, p.Creds.EGID
	d.Ino = procIno(p.PID, "")
	return d
}

// procIno is the inode number of /proc/ID/name ("" for /proc/ID), the same
// whenever its node is made again (on each access): bionic's realpath
// checks that the path it read from /proc/self/fd/N is the file it opened
// by the inode numbers, and failed with ENOENT for /proc/self/fd (Android
// 17's prng_seeder then hung, and KeyMint waiting for its entropy).
func procIno(id int, name string) uint64 {
	h := fnv.New32a()
	h.Write([]byte(name))
	return 1<<62 | uint64(uint32(id))<<24 | uint64(h.Sum32()&0xffffff)
}

func stableInos(m map[string]*vfs.Inode, id int) map[string]*vfs.Inode {
	for name, n := range m {
		n.Ino = procIno(id, name)
	}
	return m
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
	case t != nil && t.traceStopped():
		return 't'
	case p.stoppedFlag.Load():
		return 'T'
	case t != nil && t.cpu.runnable():
		return 'R'
	}
	return 'S'
}

var stateNames = map[byte]string{'R': "running", 'S': "sleeping", 'Z': "zombie", 'T': "stopped", 't': "tracing stop"}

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
	var sc sched
	if t == nil {
		t = p.leader()
	}
	if t != nil {
		sc = t.getSched()
	}
	prio := 20 + sc.nice
	if sc.priority > 0 {
		prio = -1 - sc.priority
	}
	u := p.usage()
	// startstack: bionic finds the main thread's stack in maps by it.
	return fmt.Sprintf("%d (%s) %c %d %d %d %d %d 4194560 %d 0 0 0 %d %d %d %d %d %d %d 0 %d %d %d 18446744073709551615 0 0 %d 0 0 0 0 0 0 0 0 0 17 0 %d %d 0 0 0 0 0 0 0 0 0 0 0\n",
		id, name, p.state(t), ppid, p.PGID, p.SID, ttyNr, tpgid, p.faults.Load(),
		ticks(cpu.user), ticks(cpu.sys), ticks(kids.user), ticks(kids.sys), prio, sc.nice,
		nthreads, ticks(p.start.Sub(p.k.bootAt())), uint64(u.Size)*mm.PageSize, u.RSS, p.startStack.Load(), sc.priority, sc.policy)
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
	line("TracerPid", "%d", t.tracerPID())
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
			{"VmSize", u.Size}, {"VmLck", 0}, {"VmPin", 0}, {"VmHWM", u.Peak}, {"VmRSS", u.RSS},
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
	var sec *seccomp
	if t != nil {
		sec = t.seccomp.Load()
	}
	line("Seccomp", "%d", sec.mode())
	line("Seccomp_filters", "%d", sec.filters())
	cpus := p.k.cpuset()
	if t != nil {
		if c := t.getSched().cpus() & cpus; c != 0 {
			cpus = c
		}
	}
	line("Cpus_allowed", "%x", cpus)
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
		sb.WriteString(mapsLine(v.Start, v.End, string(perm), v.Off, name))
	}
	return sb.String()
}

// mapsLine is a line of /proc/PID/maps as Linux writes it (show_map_vma):
// the inode is followed by a space also when no name follows, and a name
// starts after the line is padded to 72 columns and one space more.
// Parsers depend on both: crashpad reads the inode up to its space, and
// without one read on into the next line ("format error", and Chrome's
// CHECK).
func mapsLine(start, end uint64, perm string, off uint64, name string) string {
	line := fmt.Sprintf("%08x-%08x %s %08x 00:00 0 ", start, end, perm, off)
	if name != "" {
		const pad = 25 + 8*6 - 1 // seq_setwidth's of 64-bit kernels
		if len(line) < pad {
			line += strings.Repeat(" ", pad-len(line))
		}
		line += " " + name
	}
	return line + "\n"
}

// SetupMounts populates /proc, /dev, /sys and /dev/shm on the root.
func (k *Kernel) SetupMounts() {
	k.limitCPUs()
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
	k.ownMount(procMount)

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
	if k.Privileged {
		k.setupLoop(dev)
	}
	if k.hasFuse() {
		k.setupFuse(dev)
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
	k.shmFS = vfs.NewFS("")
	k.shmFS.Limit = int64(k.shmSize()) // ENOSPC beyond it, as on Linux
	shm := vfs.NewInode(k.shmFS, S_IFDIR|0o1777)
	k.shmFS.Root = shm
	dev.SetChild("shm", shm)
	pts := vfs.NewInode(dev.FS, S_IFDIR|0o755)
	dev.SetChild("pts", pts)
	vfs.Mount(pts, k.ptys.init())
	k.mqRoot = k.mqueueDir()
	dev.SetChild("mqueue", k.mqRoot)
	vfs.Mount(devMount, dev)
	k.ownMount(devMount)

	// /sys (mostly empty)
	sysMount := ensureDir(root, "sys")
	sys := vfs.NewDir(vfs.NewFS(""), 0o555)
	for _, d := range []string{"fs", "kernel", "class", "devices", "bus"} {
		sys.SetChild(d, vfs.NewInode(sys.FS, S_IFDIR|0o555))
	}
	k.setupSysCPU(sys)
	if k.Privileged {
		k.setupLoopSys(sys)
	}
	cg := vfs.NewInode(sys.FS, S_IFDIR|0o555)
	sys.Child("fs").SetChild("cgroup", cg)
	k.cgRoot = k.cgroupDir()
	vfs.Mount(cg, k.cgRoot)
	if k.Video {
		k.setupVideo(dev, sys)
	}
	if k.Cameras {
		k.setupCameras(dev, sys)
	}
	if k.GPU {
		k.setupGPU(dev, sys)
	}
	if k.Screen != nil {
		k.setupDisplay(dev, sys)
	}
	if k.Android {
		// Where init mounts file systems, as in Linux's sysfs.
		for _, d := range [][2]string{{"fs", "bpf"}, {"fs", "pstore"}, {"fs", "fuse"}, {"kernel", "debug"}, {"kernel", "tracing"}, {"kernel", "config"}} {
			sys.Child(d[0]).SetChild(d[1], vfs.NewInode(sys.FS, S_IFDIR|0o755))
		}
		k.sysctls = newSysctlStore(androidSysctls)
		var ifs []string
		for _, i := range k.netInterfaces() {
			ifs = append(ifs, i.name)
		}
		for n, v := range netSysctls(ifs) {
			if _, ok := k.sysctls.vals[n]; !ok {
				k.sysctls.vals[n] = v
			}
		}
		k.setupKmsg(dev)
		// What Android's first stage makes, which bacon has not.
		for _, d := range []string{"socket", "dm-user"} {
			if dev.Child(d) == nil {
				dev.SetChild(d, vfs.NewInode(dev.FS, S_IFDIR|0o755))
			}
		}
		k.setupBinder(dev)
		k.setupAshmem(dev)
		k.setupDmaHeaps(dev)
		k.setupGoldfishAS(dev)
		k.setupQemuPipes()
		k.setupIME(dev)
		if k.Location {
			k.setupGNSS(dev)
		}
		k.setupSELinux(sys)
		sys.Child("class").SetChild("net", k.sysClassNet())
	}
	vfs.Mount(sysMount, sys)
	k.ownMount(sysMount)

	// /tmp must exist and be sticky.
	if c := root.Child("tmp"); c == nil {
		root.SetChild("tmp", vfs.NewInode(root.FS, S_IFDIR|0o1777))
	}
}

// setupSysCPU makes /sys/devices/system/cpu with the CPUs of /proc/cpuinfo:
// the lists possible, present and online, and a directory for each CPU.
// Programs size themselves by them: tcmalloc (MongoDB) stops if it cannot
// read possible, glibc's get_nprocs_conf counts the directories. As in
// Linux, a cpuset does not change them.
func (k *Kernel) setupSysCPU(sys *vfs.Inode) {
	n := runtime.NumCPU()
	dir := vfs.NewInode(sys.FS, S_IFDIR|0o755)
	system := vfs.NewInode(sys.FS, S_IFDIR|0o755)
	sys.Child("devices").SetChild("system", system)
	system.SetChild("cpu", dir)
	all := cpuRange(n)
	for name, text := range map[string]string{
		"possible": all, "present": all, "online": all, "offline": "\n",
		"kernel_max": fmt.Sprintf("%d\n", max(n, 8192)-1),
	} {
		dir.SetChild(name, genText(func() string { return text }))
	}
	for i := range n {
		dir.SetChild(fmt.Sprintf("cpu%d", i), vfs.NewInode(sys.FS, S_IFDIR|0o755))
	}
}

// cpuRange is the list of CPUs 0 to n-1 as /sys has it: "0-7", or "0".
func cpuRange(n int) string {
	if n <= 1 {
		return "0\n"
	}
	return fmt.Sprintf("0-%d\n", n-1)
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
		k.addShared(f.Inode, o)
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

// addShared makes o the object of n's shared mappings. The map holds it
// as its creator, until no mapping does any more (sharedIdle). Called with
// k.sharedMu held.
func (k *Kernel) addShared(n *vfs.Inode, o *mm.SharedObject) {
	k.sharedObjs[n] = o
	n.Shared.Store(true)
	o.SetIdle(func() { k.sharedIdle(n, o) })
}

// sharedIdle forgets o, the object of n's shared mappings, once none is
// left: what they stored is written back, their pages are freed, and n
// (with its contents, if it was unlinked) is no longer held. A mapping made
// later gets a new object, which reads the file again.
func (k *Kernel) sharedIdle(n *vfs.Inode, o *mm.SharedObject) {
	k.sharedMu.Lock()
	if k.sharedObjs[n] != o || !o.Idle() { // mapped again meanwhile
		k.sharedMu.Unlock()
		return
	}
	delete(k.sharedObjs, n)
	n.Shared.Store(false)
	k.sharedMu.Unlock()
	// Nothing can hold it any more: mappings take it from the map, or from
	// another mapping.
	o.Release()
}

// sharedObject returns the page cache object of an inode if it is mmapped.
func (k *Kernel) sharedObject(n *vfs.Inode) *mm.SharedObject {
	if !n.Shared.Load() {
		return nil
	}
	k.sharedMu.Lock()
	defer k.sharedMu.Unlock()
	return k.sharedObjs[n]
}

// cmdline is /proc/PID/cmdline: the strings of argv as they are in the
// process's memory now, as Linux reads them, so that what a program wrote
// over them shows (Android's zygote names each child so: ps, pidof). Where
// that is not known (a restored process, one whose memory is gone), argv
// as exec had it.
func (p *Process) cmdline() []byte {
	p.mu.Lock()
	args, mm := p.args, p.MM
	p.mu.Unlock()
	if args[0] == 0 || args[1] <= args[0] || args[1]-args[0] > 1<<20 || mm == nil {
		return nulJoin(p.Argv)
	}
	b := make([]byte, args[1]-args[0])
	if mm.CopyIn(args[0], b) != nil {
		return nulJoin(p.Argv)
	}
	// As Linux: a program that has written over the NUL at the end
	// (setproctitle) has its title end at the first NUL.
	if b[len(b)-1] != 0 {
		if i := bytes.IndexByte(b, 0); i >= 0 {
			b = b[:i+1]
		}
	}
	return b
}

// oomScoreAdjNode is /proc/PID/oom_score_adj, which keeps what is written to
// it (-1000 to 1000), as programs and test suites read it back.
func (p *Process) oomScoreAdjNode() *vfs.Inode {
	n := genText(func() string { return strconv.Itoa(int(p.oomScoreAdj.Load())) + "\n" })
	n.Mode = S_IFREG | 0o644
	n.Put = func(b []byte) error {
		v, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || v < -1000 || v > 1000 {
			return EINVAL
		}
		p.oomScoreAdj.Store(int32(v))
		return nil
	}
	return n
}
