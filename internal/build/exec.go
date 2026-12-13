//go:build windows

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	gwpb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/solver/pb"
	"golang.org/x/sys/windows"

	"github.com/shibukawa/tct/internal/container"
	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

// step is a command (RUN) being executed.
type step struct {
	e       *Engine
	ctx     context.Context
	id      string // of the container
	op      *pb.ExecOp
	ins     []*ref
	secrets map[string][]byte // those that were found
	out     func(stream int64) io.Writer
}

// run executes the command in a container and returns the changed mounts.
func (s *step) run() ([]*ref, error) {
	op, ins := s.op, s.ins
	if op.Meta == nil || len(op.Meta.Args) == 0 {
		return nil, errors.New("no command specified")
	}
	for _, d := range op.CdiDevices {
		if !d.Optional {
			return nil, fmt.Errorf("device %s is not supported", d.Name)
		}
	}
	input := func(i int64) (*ref, error) {
		if i == -1 {
			return &ref{}, nil
		}
		if i < 0 || int(i) >= len(ins) {
			return nil, fmt.Errorf("invalid mount input %d", i)
		}
		return ins[i], nil
	}
	var rootMount *pb.Mount
	var mounts []*pb.Mount
	for _, m := range op.Mounts {
		if path.Clean(m.Dest) == "/" {
			rootMount = m
		} else {
			mounts = append(mounts, m)
		}
	}
	if rootMount == nil {
		return nil, errors.New("no root file system")
	}
	if rootMount.Selector != "" && path.Clean("/"+rootMount.Selector) != "/" {
		return nil, errors.New("running in a subdirectory of an image is not supported")
	}
	rootRef, err := input(rootMount.Input)
	if err != nil {
		return nil, err
	}
	// Parents before children.
	sort.SliceStable(mounts, func(a, b int) bool {
		return strings.Count(path.Clean(mounts[a].Dest), "/") < strings.Count(path.Clean(mounts[b].Dest), "/")
	})

	ms := &execMounts{s: s, input: input}
	defer ms.close()
	// Locked in a fixed order, so that two steps cannot wait for each other.
	var ids []string
	for _, m := range mounts {
		if m.MountType == pb.MountType_CACHE {
			ids = append(ids, cacheID(m))
		}
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		unlock, err := s.e.lockMount(s.ctx, id)
		if err != nil {
			return nil, err
		}
		ms.unlock = append(ms.unlock, unlock)
	}

	env := slices.Clone(op.Meta.Env)
	if p := op.Meta.ProxyEnv; p != nil {
		for _, kv := range [][2]string{
			{"HTTP_PROXY", p.HttpProxy}, {"HTTPS_PROXY", p.HttpsProxy}, {"FTP_PROXY", p.FtpProxy},
			{"NO_PROXY", p.NoProxy}, {"ALL_PROXY", p.AllProxy},
		} {
			if kv[1] != "" {
				env = append(env, kv[0]+"="+kv[1], strings.ToLower(kv[0])+"="+kv[1])
			}
		}
	}
	for _, se := range op.Secretenv {
		if b, ok := s.secrets[se.ID]; ok {
			env = append(env, se.Name+"="+string(b))
		}
	}

	im := &image.Image{ID: "build"}
	im.Config.RootFS.DiffIDs = rootRef.layers
	spec := container.Spec{
		Image: im, Name: "build", ImageName: "build", Cmd: op.Meta.Args, EntrypointSet: true, Env: env,
		WorkingDir: op.Meta.Cwd, User: op.Meta.User, Hostname: op.Meta.Hostname,
		RAM: memory(), Trace: s.e.Trace, NoNetwork: op.Network == pb.NetMode_NONE,
		Stdout: s.out(1), Stderr: s.out(2),
	}
	if spec.Hostname == "" {
		spec.Hostname = "buildkitsandbox"
	}
	for _, h := range op.Meta.ExtraHosts {
		spec.ExtraHosts = append(spec.ExtraHosts, h.Host+":"+h.IP)
	}
	var snap *vfs.Snapshot
	spec.Prepare = func(c *container.Container) error {
		for _, m := range mounts {
			if err := ms.mount(c, m); err != nil {
				return fmt.Errorf("mount %s: %w", m.Dest, err)
			}
		}
		// The mountpoints, /etc/hosts and so on are in place already and do
		// not count as changes.
		snap = vfs.TakeSnapshot(c.Root)
		c.Root.FS.ReadOnly = rootMount.Readonly
		return nil
	}

	c, err := container.Create(s.e.Store, s.id, spec)
	if err != nil {
		return nil, err
	}
	defer c.Remove()
	defer c.Close()
	if err := c.Start(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(s.ctx, func() { c.K.Kill() })
	code := c.Wait()
	stop()
	c.Stop()
	if err := ms.save(); err != nil {
		return nil, err
	}
	if s.ctx.Err() != nil {
		return nil, context.Cause(s.ctx)
	}
	ok := code == 0
	if len(op.Meta.ValidExitCodes) > 0 {
		ok = slices.Contains(op.Meta.ValidExitCodes, int32(code))
	}
	if !ok {
		return nil, fmt.Errorf("process %q did not complete successfully: %w", strings.Join(op.Meta.Args, " "), &gwpb.ExitError{ExitCode: uint32(code)})
	}

	var outs []*ref
	set := func(i int64, r *ref) {
		for int(i) >= len(outs) {
			outs = append(outs, nil)
		}
		outs[i] = r
	}
	if i := rootMount.Output; i >= 0 {
		r := rootRef
		if !rootMount.Readonly {
			if r, err = s.e.commit(rootRef, snap, runtimeFile); err != nil {
				return nil, err
			}
		}
		set(i, r)
	}
	for _, o := range ms.outputs {
		r, err := s.e.commit(o.base, o.snap, nil)
		if err != nil {
			return nil, err
		}
		set(o.index, r)
	}
	return outs, nil
}

// runtimeFile reports the files that belong to the running container rather
// than to the image.
func runtimeFile(p string) bool {
	switch p {
	case "/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/proc", "/dev", "/sys":
		return true
	}
	return false
}

// execMounts are the additional mounts of a command.
type execMounts struct {
	s       *step
	input   func(int64) (*ref, error)
	trees   []*tree
	unlock  []func()
	caches  map[string]*vfs.Inode // by directory
	outputs []mountOutput
}

type mountOutput struct {
	index int64
	base  *ref
	snap  *vfs.Snapshot
}

func (ms *execMounts) close() {
	for _, root := range ms.caches {
		root.FS.CloseFiles()
	}
	for _, t := range ms.trees {
		t.close()
	}
	for _, f := range ms.unlock {
		f()
	}
}

// save writes the cache mounts back, also after a failed command.
func (ms *execMounts) save() error {
	for dir, root := range ms.caches {
		if err := vfs.SaveTree(dir, root); err != nil {
			return fmt.Errorf("save cache mount: %w", err)
		}
	}
	return nil
}

func (ms *execMounts) open(i int64) (*tree, error) {
	r, err := ms.input(i)
	if err != nil {
		return nil, err
	}
	t, err := ms.s.e.openTree(r, "")
	if err != nil {
		return nil, err
	}
	ms.trees = append(ms.trees, t)
	return t, nil
}

func (ms *execMounts) mount(c *container.Container, m *pb.Mount) error {
	switch m.MountType {
	case pb.MountType_BIND:
		t, err := ms.open(m.Input)
		if err != nil {
			return err
		}
		n, err := t.lookup(m.Selector)
		if err != nil {
			return pathErr("lookup", "/"+strings.TrimPrefix(m.Selector, "/"), err)
		}
		if m.Output >= 0 {
			if n != t.root {
				return errors.New("outputs of partial mounts are not supported")
			}
			ms.outputs = append(ms.outputs, mountOutput{m.Output, t.base, vfs.TakeSnapshot(t.root)})
		}
		t.root.FS.ReadOnly = m.Readonly
		return attach(c, m.Dest, n)
	case pb.MountType_CACHE:
		n, err := ms.cache(m)
		if err != nil {
			return err
		}
		return attach(c, m.Dest, n)
	case pb.MountType_TMPFS:
		return attach(c, m.Dest, vfs.NewDir(vfs.NewFS(""), 0o1777))
	case pb.MountType_SECRET:
		so := m.SecretOpt
		if so == nil {
			return errors.New("invalid secret mount")
		}
		b, ok := ms.s.secrets[so.ID]
		if !ok {
			return nil // optional
		}
		n := newFile(vfs.NewFS(""), b, so.Mode&0o7777)
		n.UID, n.GID = so.Uid, so.Gid
		return attach(c, m.Dest, n)
	case pb.MountType_SSH:
		if m.SSHOpt.GetOptional() {
			return nil
		}
		return errors.New("ssh mounts are not supported")
	}
	return fmt.Errorf("unsupported mount type %s", m.MountType)
}

func cacheID(m *pb.Mount) string {
	if id := m.GetCacheOpt().GetID(); id != "" {
		return id
	}
	return m.Dest
}

func (e *Engine) mountDir(id string) string { return e.dir("mounts", hash("mount", id)) }

// lockMount reserves a cache mount, also against other tct processes.
func (e *Engine) lockMount(ctx context.Context, id string) (unlock func(), err error) {
	dir := e.mountDir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) && !errors.Is(err, windows.ERROR_IO_PENDING) {
			f.Close()
			return nil, fmt.Errorf("lock cache mount: %w", err)
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			f.Close()
			return nil, context.Cause(ctx)
		}
	}
}

// cache returns the tree of a cache mount. All sharing modes behave like
// "locked".
func (ms *execMounts) cache(m *pb.Mount) (*vfs.Inode, error) {
	id := cacheID(m)
	dir := ms.s.e.mountDir(id)
	if n := ms.caches[dir]; n != nil {
		return n, nil
	}
	root, err := vfs.LoadTree(dir)
	if err != nil {
		return nil, err
	}
	if root == nil {
		if root, err = vfs.NewStoredTree(dir); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, "id"), []byte(id), 0o644); err != nil {
			return nil, err
		}
		if m.Input >= 0 {
			// The first use starts with the contents given by "from".
			t, err := ms.open(m.Input)
			if err != nil {
				return nil, err
			}
			sel := path.Clean("/" + m.Selector)
			cp, err := newCopier(ms.s.ctx, t.root, root, &pb.FileActionCopy{
				Src: sel, Dest: "/", DirCopyContents: true, FollowSymlink: true, CreateDestPath: true, Mode: -1, Timestamp: -1,
			}, nil)
			if err != nil {
				return nil, err
			}
			if err := cp.run(sel, "/"); err != nil {
				return nil, err
			}
			if p, err := realPath(t.root, sel, true); err == nil {
				if n := at(t.root, p); n != nil && n.IsDir() {
					root.Mode, root.UID, root.GID = n.Mode, n.UID, n.GID
				}
			}
		}
	}
	if ms.caches == nil {
		ms.caches = map[string]*vfs.Inode{}
	}
	ms.caches[dir] = root
	return root, nil
}

// attach mounts n at dest, creating the mountpoint.
func attach(c *container.Container, dest string, n *vfs.Inode) error {
	if n.IsDir() {
		mp, err := c.MkdirAll(dest)
		if err != nil {
			return err
		}
		vfs.Mount(mp, n)
		return nil
	}
	dir, err := c.MkdirAll(path.Dir(path.Clean("/" + dest)))
	if err != nil {
		return err
	}
	name := path.Base(dest)
	mp, err := vfs.Walker{Root: c.K.Root}.Lookup(dir, name, true)
	if err != nil {
		if mp, err = dir.Create(name, linux.S_IFREG|0o644, 0, 0); err != nil {
			return err
		}
	}
	if mp.IsDir() {
		return pathErr("mount", dest, linux.EISDIR)
	}
	vfs.Mount(mp, n)
	return nil
}
