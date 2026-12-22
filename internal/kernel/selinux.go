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
)

type selinuxFS struct {
	k       *Kernel
	fs      *vfs.FS
	mu      sync.Mutex
	enforce bool
	loads   uint32
	status  *mm.SharedObject // struct selinux_kernel_status, mapped by libselinux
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
		file(name, 0o444, func() FileOps { return &selinuxText{get: func() string { return v }} })
	}
	file("enforce", 0o644, func() FileOps {
		return &selinuxText{get: func() string {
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
		return &selinuxText{get: func() string { return "" }, set: func(string) error {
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
			x := &selinuxText{}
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
	for _, name := range []string{"create", "member", "relabel"} {
		answer(name, func(req []string) string { return req[0] + "\x00" })
	}
	text("policyvers", "33")
	text("mls", "1")
	text("deny_unknown", "0") // classes the policy lacks are allowed
	text("reject_unknown", "0")
	text("checkreqprot", "0")
	null := vfs.NewInode(s.fs, S_IFCHR|0o666)
	null.Rdev = vfs.Mkdev(1, 3)
	root.SetChild("null", null)
	for _, d := range []string{"booleans", "class", "policy_capabilities"} {
		root.SetChild(d, vfs.NewInode(s.fs, S_IFDIR|0o555))
	}
	initial := vfs.NewInode(s.fs, S_IFDIR|0o555)
	root.SetChild("initial_contexts", initial)
	for _, name := range []string{"kernel", "init"} {
		n := vfs.NewInode(s.fs, S_IFREG|0o444)
		n.Dev = selinuxOpener(func() FileOps { return &selinuxText{get: func() string { return selinuxKernel }} })
		initial.SetChild(name, n)
	}

	fsDir := sys.Child("fs")
	mnt := vfs.NewInode(fsDir.FS, S_IFDIR|0o755)
	fsDir.SetChild("selinux", mnt)
	vfs.Mount(mnt, root)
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

// selinuxText is a small file whose content is made when it is read; a
// write sets it. Reads start from the beginning of the file.
type selinuxText struct {
	fileBase
	mu  sync.Mutex
	get func() string
	set func(string) error
	off int
}

func (x *selinuxText) Read(t *Thread, f *File, p []byte) (int, error) {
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

func (x *selinuxText) Pread(t *Thread, f *File, p []byte, off int64) (int, error) {
	s := x.get()
	if off >= int64(len(s)) {
		return 0, nil
	}
	return copy(p, s[off:]), nil
}

func (x *selinuxText) Write(t *Thread, f *File, p []byte) (int, error) {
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

func (x *selinuxText) Seek(f *File, off int64, whence int) (int64, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if whence != 0 || off < 0 {
		return 0, EINVAL
	}
	x.off = int(off)
	return off, nil
}

func (x *selinuxText) Stat(*File) (Stat, error) {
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
			return &selinuxText{get: func() string {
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
