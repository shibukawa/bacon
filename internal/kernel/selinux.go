package kernel

// SELinux as Android expects to find it, permissive: selinuxfs at
// /sys/fs/selinux and the labels of processes in /proc/PID/attr. Nothing is
// enforced. Every access is allowed (and decided, so that libselinux asks
// once); a policy written to load is taken and dropped; a new label is that
// of its creator. Android's programs check that SELinux is there
// (servicemanager stops without the status page), not what it decides.
//
// libselinux finds the file system by its magic number. Only containers with
// Kernel.Android have it: other programs that find SELinux would label
// files and ask about their accesses.

import (
	"regexp"
	"strconv"
	"strings"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	selinuxMagic = 0xf97cff8c
	// selinuxKernel is the label of processes before any other is set.
	selinuxKernel = "u:r:kernel:s0"
	// selinuxUnlabeled is the label of files that have none.
	selinuxUnlabeled = "u:object_r:unlabeled:s0"
)

type selinuxFS struct {
	k       *Kernel
	fs      *vfs.FS
	mu      sync.Mutex
	enforce bool
	loads   uint32
	status  *mm.SharedObject // struct selinux_kernel_status, mapped by libselinux
	classes map[string]*selinuxClass

	policyOnce sync.Once
	policy     *selinuxPolicy

	fcOnce sync.Once
	fc     []fcSpec // file_contexts, in the order they are tried
	labels sync.Map // *vfs.Inode -> label from file_contexts
}

// selinuxClass is a class as libselinux finds it: a number, and one for
// each permission that it asks about. There is no policy to take them
// from, so they are numbered as they are asked for.
type selinuxClass struct {
	index int
	dir   *vfs.Inode
	perms map[string]*vfs.Inode
}

// setupSELinux makes /sys/fs/selinux.
func (k *Kernel) setupSELinux(sys *vfs.Inode) {
	s := &selinuxFS{k: k, fs: vfs.NewFS("")}
	k.selinux = s
	s.status = mm.NewSharedObject(k.M.Mem, nil)
	s.writeStatus()
	root := vfs.NewInode(s.fs, S_IFDIR|0o755)
	s.fs.Root = root
	file := func(name string, mode uint32, open func() FileOps) {
		n := vfs.NewInode(s.fs, S_IFREG|mode)
		n.Dev = selinuxOpener(open)
		root.SetChild(name, n)
	}
	text := func(name, v string) {
		file(name, 0o444, func() FileOps { return &textFile{get: func() string { return v }} })
	}
	file("enforce", 0o644, func() FileOps {
		return &textFile{get: func() string {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.enforce {
				return "1"
			}
			return "0"
		}, set: func(v string) error {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return EINVAL
			}
			s.mu.Lock()
			s.enforce = n != 0
			s.mu.Unlock()
			s.writeStatus()
			return nil
		}}
	})
	file("status", 0o444, func() FileOps { return &selinuxStatus{s: s} })
	file("load", 0o600, func() FileOps {
		return &textFile{get: func() string { return "" }, set: func(string) error {
			s.mu.Lock()
			s.loads++
			s.mu.Unlock()
			s.writeStatus()
			return nil
		}}
	})
	// Transaction files: a request is written, the answer read from the
	// same open file.
	answer := func(name string, f func(req []string) string) {
		file(name, 0o666, func() FileOps {
			x := &textFile{}
			x.set = func(v string) error {
				req := strings.Fields(strings.TrimRight(v, "\x00"))
				if len(req) == 0 {
					return EINVAL
				}
				a := f(req)
				x.get = func() string { return a }
				return nil
			}
			x.get = func() string { return "" }
			return x
		})
	}
	answer("access", func([]string) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		// allowed decided auditallow auditdeny seqno flags (permissive)
		return "ffffffff ffffffff 0 ffffffff " + strconv.Itoa(int(s.loads)) + " 1"
	})
	answer("context", func(req []string) string { return req[0] + "\x00" })
	// create, member, relabel: scon tcon class. A process takes the domain
	// of its program, an object the label of what it is made in.
	for _, name := range []string{"create", "member", "relabel"} {
		answer(name, func(req []string) string {
			if len(req) < 3 {
				return req[0] + "\x00"
			}
			if c := s.class("process"); c != nil && req[2] == strconv.Itoa(c.index) {
				return s.execDomain(req[0], req[1]) + "\x00"
			}
			return req[1] + "\x00"
		})
	}
	text("policyvers", "33")
	text("mls", "1")
	text("deny_unknown", "0") // classes the policy lacks are allowed
	text("reject_unknown", "0")
	file("checkreqprot", 0o644, func() FileOps { // init writes it; nothing reads it
		return &textFile{get: func() string { return "0" }, set: func(string) error { return nil }}
	})
	null := vfs.NewInode(s.fs, S_IFCHR|0o666)
	null.Rdev = vfs.Mkdev(1, 3)
	root.SetChild("null", null)
	for _, d := range []string{"booleans", "policy_capabilities"} {
		root.SetChild(d, vfs.NewInode(s.fs, S_IFDIR|0o555))
	}
	classes := vfs.NewInode(s.fs, S_IFDIR|0o555)
	classes.GenChild = func(name string) *vfs.Inode {
		if c := s.class(name); c != nil {
			return c.dir
		}
		return nil
	}
	root.SetChild("class", classes)
	initial := vfs.NewInode(s.fs, S_IFDIR|0o555)
	root.SetChild("initial_contexts", initial)
	for _, name := range []string{"kernel", "init"} {
		n := vfs.NewInode(s.fs, S_IFREG|0o444)
		n.Dev = selinuxOpener(func() FileOps { return &textFile{get: func() string { return selinuxKernel }} })
		initial.SetChild(name, n)
	}

	fsDir := sys.Child("fs")
	mnt := vfs.NewInode(fsDir.FS, S_IFDIR|0o755)
	fsDir.SetChild("selinux", mnt)
	vfs.Mount(mnt, root)
}

// class returns a class of the policy, as libselinux reads it: its number
// and those of its permissions, as the kernel numbers them. A class that the
// policy lacks is nil (unknown, so allowed).
func (s *selinuxFS) class(name string) *selinuxClass {
	pol := s.loadPolicy()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.classes == nil {
		s.classes = map[string]*selinuxClass{}
	}
	if c := s.classes[name]; c != nil {
		return c
	}
	index, ok := pol.index[name]
	if !ok {
		return nil
	}
	c := &selinuxClass{index: index, perms: map[string]*vfs.Inode{}}
	s.classes[name] = c
	num := func(v int) *vfs.Inode {
		n := vfs.NewInode(s.fs, S_IFREG|0o444)
		n.Dev = selinuxOpener(func() FileOps { return &textFile{get: func() string { return strconv.Itoa(v) }} })
		return n
	}
	c.dir = vfs.NewInode(s.fs, S_IFDIR|0o555)
	c.dir.SetChild("index", num(c.index))
	perms := vfs.NewInode(s.fs, S_IFDIR|0o555)
	for i, p := range pol.perms[name] {
		perms.SetChild(p, num(i+1))
	}
	c.dir.SetChild("perms", perms)
	return c
}

// selinuxPolicy is what bacon takes from the policy (CIL) of the image: the
// classes with their permissions, and the domains that programs start in.
type selinuxPolicy struct {
	index map[string]int         // class -> number (classorder, from 1)
	perms map[string][]string    // class -> permissions, common ones first
	trans map[[2]string]string   // (domain, type of the program) -> new domain
	genfs map[string][]genfsRule // by file system type: labels by path, for those without xattrs
}

// genfsRule labels the files of a file system below a path (genfscon).
type genfsRule struct{ path, label string }

// policyFiles hold the policy. The classes are in the platform's.
var policyFiles = []string{
	"/system/etc/selinux/plat_sepolicy.cil",
	"/system_ext/etc/selinux/system_ext_sepolicy.cil",
	"/product/etc/selinux/product_sepolicy.cil",
	"/vendor/etc/selinux/vendor_sepolicy.cil",
	"/odm/etc/selinux/odm_sepolicy.cil",
}

var (
	cilCommon      = regexp.MustCompile(`(?m)^\((common|class) (\S+) \(([^)]*)\)\)`)
	cilClassOrder  = regexp.MustCompile(`(?m)^\(classorder \(([^)]*)\)\)`)
	cilClassCommon = regexp.MustCompile(`(?m)^\(classcommon (\S+) (\S+)\)`)
	cilProcTrans   = regexp.MustCompile(`(?m)^\(typetransition (\S+) (\S+) process (\S+)\)`)
	cilGenfs       = regexp.MustCompile(`(?m)^\(genfscon (\S+) "?([^" ]+)"? \((\S+) (\S+) (\S+) `)
)

func (s *selinuxFS) loadPolicy() *selinuxPolicy {
	s.policyOnce.Do(func() {
		pol := &selinuxPolicy{index: map[string]int{}, perms: map[string][]string{}, trans: map[[2]string]string{}, genfs: map[string][]genfsRule{}}
		commons, own, uses := map[string][]string{}, map[string][]string{}, map[string]string{}
		var order []string
		for _, name := range policyFiles {
			b, err := s.k.readFileUpTo(name, 64<<20)
			if err != nil {
				continue
			}
			for _, m := range cilCommon.FindAllSubmatch(b, -1) {
				if string(m[1]) == "common" {
					commons[string(m[2])] = strings.Fields(string(m[3]))
				} else {
					own[string(m[2])] = strings.Fields(string(m[3]))
				}
			}
			for _, m := range cilClassOrder.FindAllSubmatch(b, -1) {
				for _, c := range strings.Fields(string(m[1])) {
					if c != "unordered" {
						order = append(order, c)
					}
				}
			}
			for _, m := range cilClassCommon.FindAllSubmatch(b, -1) {
				uses[string(m[1])] = string(m[2])
			}
			for _, m := range cilProcTrans.FindAllSubmatch(b, -1) {
				pol.trans[[2]string{string(m[1]), string(m[2])}] = string(m[3])
			}
			for _, m := range cilGenfs.FindAllSubmatch(b, -1) {
				fs := string(m[1])
				pol.genfs[fs] = append(pol.genfs[fs], genfsRule{string(m[2]), string(m[3]) + ":" + string(m[4]) + ":" + string(m[5]) + ":s0"})
			}
		}
		for _, c := range order {
			if _, ok := pol.index[c]; !ok {
				pol.index[c] = len(pol.index) + 1
			}
		}
		for c, p := range own {
			if _, ok := pol.index[c]; !ok {
				pol.index[c] = len(pol.index) + 1
			}
			pol.perms[c] = append(append([]string(nil), commons[uses[c]]...), p...)
		}
		s.policy = pol
	})
	return s.policy
}

// execDomain is the domain that a program labeled file starts in when scon
// runs it: the policy's type transition, else by Android's convention domain
// X for type X_exec. Without either the process stays in scon (init refuses
// to start a service so).
func (s *selinuxFS) execDomain(scon, file string) string {
	sp, fp := strings.Split(scon, ":"), strings.Split(file, ":")
	if len(sp) < 4 || len(fp) < 3 {
		return scon
	}
	d, ok := s.loadPolicy().trans[[2]string{sp[2], fp[2]}]
	if !ok {
		if d, ok = strings.CutSuffix(fp[2], "_exec"); !ok || d == "" {
			return scon
		}
	}
	sp[2] = d
	return strings.Join(sp, ":")
}

// fcSpec is a line of file_contexts.
type fcSpec struct {
	re    *regexp.Regexp
	mode  uint32 // S_IF* that the file must be, or 0
	label string
}

// fileContexts are the files restorecon labels by, in the order Android's
// libselinux loads them.
var fileContexts = []string{
	"/system/etc/selinux/plat_file_contexts",
	"/system_ext/etc/selinux/system_ext_file_contexts",
	"/product/etc/selinux/product_file_contexts",
	"/vendor/etc/selinux/vendor_file_contexts",
	"/odm/etc/selinux/odm_file_contexts",
}

// loadFC reads the file contexts of the container. As in libselinux, the
// last line that matches wins, and lines without a pattern after all others.
func (s *selinuxFS) loadFC() {
	var pattern, exact []fcSpec
	types := map[string]uint32{"--": S_IFREG, "-d": S_IFDIR, "-c": S_IFCHR, "-b": S_IFBLK, "-s": S_IFSOCK, "-l": S_IFLNK, "-p": S_IFIFO}
	for _, name := range fileContexts {
		b, err := s.k.readFile(name)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 || strings.HasPrefix(f[0], "#") {
				continue
			}
			sp := fcSpec{label: f[len(f)-1]}
			if len(f) == 3 {
				sp.mode = types[f[1]]
			}
			re, err := regexp.Compile("^(?:" + f[0] + ")$")
			if err != nil {
				continue
			}
			sp.re = re
			if strings.ContainsAny(f[0], ".^$?*+|[({\\") {
				pattern = append(pattern, sp)
			} else {
				exact = append(exact, sp)
			}
		}
	}
	s.fc = append(pattern, exact...)
}

// labelOf is the label of a file: its own, else fileLabel's.
func (s *selinuxFS) labelOf(path string, n *vfs.Inode) string {
	if v, ok := n.Xattr["security.selinux"]; ok {
		return strings.TrimRight(string(v), "\x00")
	}
	return s.fileLabel(path, n)
}

// genfsLabel is the label of a file of a file system that policy labels by
// path (genfscon): the rule of the longest path that the file is below.
// rel is its path from the root of the file system.
func (s *selinuxFS) genfsLabel(fs, rel string) (string, bool) {
	best, label := -1, ""
	for _, r := range s.loadPolicy().genfs[fs] {
		under := rel == r.path || strings.HasPrefix(rel, strings.TrimSuffix(r.path, "/")+"/") || r.path == "/"
		if under && len(r.path) > best {
			best, label = len(r.path), r.label
		}
	}
	return label, best >= 0
}

// fileLabel is the label of a file that has none of its own: by genfscon
// for bpffs, else what restorecon would give it, else unlabeled.
func (s *selinuxFS) fileLabel(path string, n *vfs.Inode) string {
	if b := s.k.bpfs; b != nil && b.isBpfFS(n.FS) {
		// bpffs is mounted at /sys/fs/bpf, where Android mounts it.
		rel := "/" + strings.TrimPrefix(strings.TrimPrefix(path, "/sys/fs/bpf"), "/")
		if l, ok := s.genfsLabel("bpf", rel); ok {
			return l
		}
	}
	if l, ok := s.labels.Load(n); ok {
		return l.(string)
	}
	s.fcOnce.Do(s.loadFC)
	label := selinuxUnlabeled
	for i := len(s.fc) - 1; i >= 0; i-- {
		sp := &s.fc[i]
		if (sp.mode == 0 || n.Mode&S_IFMT == sp.mode) && sp.re.MatchString(path) {
			if sp.label != "<<none>>" {
				label = sp.label
			}
			break
		}
	}
	s.labels.Store(n, label)
	return label
}

func (s *selinuxFS) writeStatus() {
	s.mu.Lock()
	var b [20]byte // version, sequence, enforcing, policyload, deny_unknown
	ble.PutUint32(b[0:], 1)
	if s.enforce {
		ble.PutUint32(b[8:], 1)
	}
	ble.PutUint32(b[12:], s.loads)
	s.mu.Unlock()
	s.status.WriteAt(b[:], 0)
}

type selinuxOpener func() FileOps

func (o selinuxOpener) Open(int) (any, error) { return o(), nil }

// textFile is a small file whose content is made when it is read; a
// write sets it. Reads start from the beginning of the file.
type textFile struct {
	fileBase
	mu  sync.Mutex
	get func() string
	set func(string) error
	off int
}

func (x *textFile) Read(t *Thread, f *File, p []byte) (int, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	s := x.get()
	if x.off >= len(s) {
		return 0, nil
	}
	n := copy(p, s[x.off:])
	x.off += n
	return n, nil
}

func (x *textFile) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	s := x.get()
	if off >= int64(len(s)) {
		return 0, nil
	}
	return copy(p, s[off:]), nil
}

func (x *textFile) Write(t *Thread, f *File, p []byte) (int, error) {
	if x.set == nil {
		return 0, EACCES
	}
	if err := x.set(string(p)); err != nil {
		return 0, err
	}
	x.mu.Lock()
	x.off = 0
	x.mu.Unlock()
	return len(p), nil
}

func (x *textFile) Seek(f *File, off int64, whence int) (int64, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if whence != 0 || off < 0 {
		return 0, EINVAL
	}
	x.off = int(off)
	return off, nil
}

func (x *textFile) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFREG | 0o644, Nlink: 1, Blksize: 4096}, nil
}

// selinuxStatus is the status page, which libselinux maps to see changes of
// mode and policy without asking.
type selinuxStatus struct {
	fileBase
	s *selinuxFS
}

func (x *selinuxStatus) Read(t *Thread, f *File, p []byte) (int, error) { return x.Pread(t, f, p, 0) }
func (x *selinuxStatus) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	var b [20]byte
	x.s.status.ReadAt(b[:], 0)
	if off >= int64(len(b)) {
		return 0, nil
	}
	return copy(p, b[off:]), nil
}
func (x *selinuxStatus) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFREG | 0o444, Nlink: 1, Size: 20, Blksize: 4096}, nil
}
func (x *selinuxStatus) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	if off != 0 || length > 4096 {
		return nil, 0, EINVAL
	}
	return x.s.status, 0, nil
}

// attrDir is /proc/PID/attr: the labels of the process. Writing current
// changes it (setcon); exec takes the label written to exec.
func (p *Process) attrDir() *vfs.Inode {
	label := func(get func(c *Creds) *string, mine bool) *vfs.Inode {
		n := vfs.NewInode(procFS, S_IFREG|0o666)
		n.Dev = selinuxOpener(func() FileOps {
			return &textFile{get: func() string {
				p.mu.Lock()
				defer p.mu.Unlock()
				v := *get(&p.Creds)
				if v == "" {
					return ""
				}
				return v + "\x00"
			}, set: func(v string) error {
				if !mine {
					return EACCES
				}
				p.mu.Lock()
				*get(&p.Creds) = strings.TrimRight(v, "\x00\n")
				p.mu.Unlock()
				return nil
			}}
		})
		return n
	}
	return dirNode(func() map[string]*vfs.Inode {
		return map[string]*vfs.Inode{
			"current":    label(func(c *Creds) *string { return c.selinuxCurrent() }, true),
			"prev":       label(func(c *Creds) *string { return &c.seLabelPrev }, false),
			"exec":       label(func(c *Creds) *string { return &c.seExec }, true),
			"fscreate":   label(func(c *Creds) *string { return &c.seFSCreate }, true),
			"keycreate":  label(func(c *Creds) *string { return &c.seKeyCreate }, true),
			"sockcreate": label(func(c *Creds) *string { return &c.seSockCreate }, true),
		}
	})
}

// selinuxCurrent is the label of the process, the kernel's if none is set.
func (c *Creds) selinuxCurrent() *string {
	if c.seLabel == "" {
		c.seLabel = selinuxKernel
	}
	return &c.seLabel
}

// selinuxExec gives a program that starts the label asked for by the
// process.
func (c *Creds) selinuxExec() {
	if c.seExec != "" {
		c.seLabelPrev, c.seLabel, c.seExec = c.seLabel, c.seExec, ""
	}
	c.seFSCreate, c.seKeyCreate, c.seSockCreate = "", "", ""
}
