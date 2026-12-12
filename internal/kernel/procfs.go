//go:build windows

package kernel

import (
	"crypto/rand"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"time"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vfs"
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
		m["cpuinfo"] = genText(cpuinfo)
		m["stat"] = genText(k.procStat)
		m["uptime"] = genText(func() string {
			u := k.monoNow().Seconds() - 1000
			return fmt.Sprintf("%.2f %.2f\n", u, u)
		})
		m["loadavg"] = genText(func() string {
			k.mu.Lock()
			n := len(k.procs)
			k.mu.Unlock()
			return fmt.Sprintf("0.00 0.00 0.00 1/%d %d\n", n, k.nextID)
		})
		m["version"] = genText(func() string {
			return "Linux version 6.12.0-tct (tct@tct) (gcc) #1 SMP PREEMPT_DYNAMIC\n"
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
		m["cgroups"] = genText(func() string { return "#subsys_name\thierarchy\tnum_cgroups\tenabled\n" })
		return m
	})
}

func (k *Kernel) procSys() *vfs.Inode {
	val := func(s string) *vfs.Inode { return genText(func() string { return s + "\n" }) }
	return dirNode(func() map[string]*vfs.Inode {
		return map[string]*vfs.Inode{
			"kernel": dirNode(func() map[string]*vfs.Inode {
				return map[string]*vfs.Inode{
					"hostname":           genText(func() string { return k.Hostname + "\n" }),
					"osrelease":          val("6.12.0-tct"),
					"ostype":             val("Linux"),
					"pid_max":            val("4194304"),
					"threads-max":        val("63508"),
					"ngroups_max":        val("65536"),
					"cap_last_cap":       val("40"),
					"randomize_va_space": val("2"),
					"overflowuid":        val("65534"),
					"overflowgid":        val("65534"),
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

func (k *Kernel) meminfo() string {
	mem := k.M.Mem
	total := mem.Size / 1024
	free := (mem.Size - uint64(mem.Used())*4096) / 1024
	return fmt.Sprintf("MemTotal:       %8d kB\nMemFree:        %8d kB\nMemAvailable:   %8d kB\nBuffers:               0 kB\nCached:                0 kB\nSwapCached:            0 kB\nSwapTotal:             0 kB\nSwapFree:              0 kB\nShmem:                 0 kB\n", total, free, free)
}

func (k *Kernel) procStat() string {
	var sb strings.Builder
	sb.WriteString("cpu  0 0 0 0 0 0 0 0 0 0\n")
	for i := 0; i < runtime.NumCPU(); i++ {
		fmt.Fprintf(&sb, "cpu%d 0 0 0 0 0 0 0 0 0 0\n", i)
	}
	fmt.Fprintf(&sb, "intr 0\nctxt 0\nbtime %d\nprocesses %d\nprocs_running 1\nprocs_blocked 0\n", bootTime.Unix(), k.nextID)
	return sb.String()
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
			"stat":    genText(func() string { return p.statLine(p.PID) }),
			"status":  genText(p.statusText),
			"cmdline": genFileNode(func() []byte { return nulJoin(p.Argv) }),
			"environ": genFileNode(func() []byte { return nulJoin(p.Envp) }),
			"comm":    genText(func() string { return p.Comm + "\n" }),
			"maps":    genText(p.mapsText),
			"smaps":   genText(p.smapsText),
			"smaps_rollup": genText(func() string {
				return "00000000-ffffffff ---p 00000000 00:00 0 [rollup]\nRss: 0 kB\nPss: 0 kB\nShared_Dirty: 0 kB\nPrivate_Dirty: 0 kB\n"
			}),
			"mounts": genText(k.mountsText),
			"mountinfo": genText(func() string {
				return "1 0 0:1 / / rw,relatime - overlay overlay rw\n2 1 0:2 / /proc rw - proc proc rw\n3 1 0:3 / /dev rw - tmpfs tmpfs rw\n"
			}),
			"cgroup":        genText(func() string { return "0::/\n" }),
			"limits":        genText(p.limitsText),
			"oom_score_adj": genText(func() string { return "0\n" }),
			"oom_score":     genText(func() string { return "0\n" }),
			"loginuid":      genText(func() string { return "4294967295\n" }),
			"statm":         genText(func() string { return "0 0 0 0 0 0 0\n" }),
			"io":            genText(func() string { return "rchar: 0\nwchar: 0\n" }),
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
					return fmt.Sprintf("pos:\t%d\nflags:\t0%o\nmnt_id:\t1\n", f.Off, f.Flags())
				})
			}
			return own(fm)
		})
		m["task"] = dirNode(func() map[string]*vfs.Inode {
			tm := map[string]*vfs.Inode{}
			p.mu.Lock()
			for tid := range p.threads {
				tid := tid
				tm[itoa(tid)] = dirNode(func() map[string]*vfs.Inode {
					return own(map[string]*vfs.Inode{
						"stat":   genText(func() string { return p.statLine(tid) }),
						"comm":   genText(func() string { return p.Comm + "\n" }),
						"status": genText(p.statusText),
					})
				})
			}
			p.mu.Unlock()
			return own(tm)
		})
		for _, name := range []string{"environ", "maps", "smaps", "smaps_rollup", "io", "exe", "cwd", "root"} {
			m[name].Guard = guard
		}
		m["environ"].Mode = S_IFREG | 0o400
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

func (p *Process) state() byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.zombie {
		return 'Z'
	}
	if p.stoppedFlag.Load() {
		return 'T'
	}
	return 'S'
}

var stateNames = map[byte]string{'S': "sleeping", 'Z': "zombie", 'T': "stopped"}

func (p *Process) statLine(tid int) string {
	ppid := 0
	p.mu.Lock()
	if p.parent != nil {
		ppid = p.parent.PID
	}
	nthreads := len(p.threads)
	p.mu.Unlock()
	start := p.start.Sub(bootTime) / (10 * time.Millisecond)
	cpu := p.cpuNs.Load() / 1e7
	ttyNr, tpgid := uint64(0), -1
	if t := p.ctty.Load(); t != nil {
		t.mu.Lock()
		ttyNr, tpgid = t.ino.Rdev, t.fg
		t.mu.Unlock()
	}
	return fmt.Sprintf("%d (%s) %c %d %d %d %d %d 4194560 0 0 0 0 %d 0 0 0 20 0 %d 0 %d 0 0 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0 0 0 0 0 0 0 0 0\n",
		tid, p.Comm, p.state(), ppid, p.PGID, p.SID, ttyNr, tpgid, cpu, nthreads, start+100000)
}

func (p *Process) statusText() string {
	ppid := 0
	p.mu.Lock()
	if p.parent != nil {
		ppid = p.parent.PID
	}
	nthreads := len(p.threads)
	p.mu.Unlock()
	c := p.creds()
	var groups strings.Builder
	for _, g := range c.Groups {
		fmt.Fprintf(&groups, "%d ", g)
	}
	nnp := 0
	if c.noNewPrivs {
		nnp = 1
	}
	st := p.state()
	return fmt.Sprintf("Name:\t%s\nUmask:\t%04o\nState:\t%c (%s)\nTgid:\t%d\nNgid:\t0\nPid:\t%d\nPPid:\t%d\nTracerPid:\t0\nUid:\t%d\t%d\t%d\t%d\nGid:\t%d\t%d\t%d\t%d\nFDSize:\t64\nGroups:\t%s\nVmRSS:\t   0 kB\nThreads:\t%d\nSigQ:\t0/63508\nSigPnd:\t0000000000000000\nShdPnd:\t%016x\nSigBlk:\t0000000000000000\nSigIgn:\t0000000000000000\nSigCgt:\t0000000000000000\nCapInh:\t%016x\nCapPrm:\t%016x\nCapEff:\t%016x\nCapBnd:\t%016x\nCapAmb:\t%016x\nNoNewPrivs:\t%d\nSeccomp:\t0\nCpus_allowed_list:\t0-%d\n",
		p.Comm, p.FS.Umask, st, stateNames[st], p.PID, p.PID, ppid, c.UID, c.EUID, c.SUID, c.FSUID, c.GID, c.EGID, c.SGID, c.FSGID, groups.String(), nthreads, p.sharedPending.pending(),
		c.inheritable, c.permitted, c.effective, c.bounding, c.ambient, nnp, runtime.NumCPU()-1)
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
	return "overlay / overlay rw,relatime 0 0\nproc /proc proc rw,nosuid,nodev,noexec,relatime 0 0\ntmpfs /dev tmpfs rw,nosuid,size=65536k,mode=755 0 0\ndevpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666 0 0\nsysfs /sys sysfs ro,nosuid,nodev,noexec,relatime 0 0\ntmpfs /dev/shm tmpfs rw,nosuid,nodev,noexec,relatime,size=65536k 0 0\n"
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
		n.Rdev = mkdev(major, minor)
		dev.SetChild(name, n)
	}
	chr("null", 1, 3, 0o666)
	chr("zero", 1, 5, 0o666)
	chr("full", 1, 7, 0o666)
	chr("random", 1, 8, 0o666)
	chr("urandom", 1, 9, 0o666)
	chr("tty", 5, 0, 0o666)
	chr("console", 5, 1, 0o620)
	if k.GPU {
		chr("dxg", 10, dxgMinor, 0o666)
	}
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
	dev.SetChild("shm", shm)
	pts := vfs.NewInode(dev.FS, S_IFDIR|0o755)
	dev.SetChild("pts", pts)
	vfs.Mount(pts, k.ptys.init())
	mq := vfs.NewInode(dev.FS, S_IFDIR|0o1777)
	dev.SetChild("mqueue", mq)
	vfs.Mount(devMount, dev)

	// /sys (mostly empty)
	sysMount := ensureDir(root, "sys")
	sys := vfs.NewDir(vfs.NewFS(""), 0o555)
	for _, d := range []string{"fs", "kernel", "class", "devices", "bus"} {
		sys.SetChild(d, vfs.NewInode(sys.FS, S_IFDIR|0o555))
	}
	cg := vfs.NewInode(sys.FS, S_IFDIR|0o555)
	sys.Child("fs").SetChild("cgroup", cg)
	if k.Video {
		k.setupVideo(dev, sys)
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
			o.SetWriter(w)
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
