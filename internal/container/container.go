// Package container assembles a container (root file system, mounts,
// configuration) from an image and runs it on a kernel instance.
package container

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/winevent"
)

type Bind struct {
	Host     string
	Guest    string
	ReadOnly bool
	// OwnerOnly lets only root write until the container changes the owner or
	// mode, as in a new Docker volume. Other bind mounts are open to all
	// users, as with Docker Desktop.
	OwnerOnly bool `json:",omitempty"`
	// CopyUp fills a volume that is empty with what the image has at Guest
	// before it is mounted, as Docker does for a new volume.
	CopyUp bool `json:",omitempty"`
	// Meta is a file outside Host that keeps the owners, modes and extended
	// attributes that the container gives the files, for the next mount (a
	// volume; see vfs.VolumeMeta). "": they last as long as the mount.
	Meta string `json:",omitempty"`
}

// Tmpfs is a file system in memory (docker run --tmpfs).
type Tmpfs struct {
	Path string
	Size int64  `json:",omitempty"` // bytes at most; 0 for no limit
	Mode uint32 `json:",omitempty"` // of its top directory; 0 for 01777
}

// Spec and ExecSpec are also sent to the process that runs the container
// (package shim), except for the fields that only make sense in one process.
type Spec struct {
	Image         *image.Image
	Name          string // for the event log; empty = the ID
	ImageName     string // likewise, what the user called the image
	Cmd           []string
	Entrypoint    []string // nil = image default; empty slice = none
	EntrypointSet bool
	Env           []string
	WorkingDir    string
	User          string
	Hostname      string
	TTY           bool
	Binds         []Bind
	ExtraHosts    []string
	Trace         io.Writer `json:"-"`
	// TraceOutput has a shim write the trace to the container's standard
	// error rather than its own (bacon run --strace through bacon serve).
	TraceOutput bool
	RAM         uint64
	GPU         bool                // expose the host GPUs (/dev/dxg on Windows, a Vulkan render node elsewhere)
	Publish     map[uint16]string   // container TCP port -> host listen address
	PublishUDP  map[uint16]string   // container UDP port -> host address to receive on
	MemFS       bool                // keep the writable layer in memory; discard on stop
	Audio       kernel.AudioMode    // set by AddDevice
	Video       bool                // set by AddDevice
	NoNetwork   bool                // only loopback
	Network     *kernel.NetworkSpec // other containers; nil = none
	Caps        *kernel.CapSet      // nil = kernel.DefaultCaps
	NoNewPrivs  bool

	// CPUQuota and CPUPeriod are cpu.max of the container's cgroup, in µs
	// (docker run --cpus); 0: no limit. CpusetCpus is the CPUs that it may
	// use, like "0-3" (--cpuset-cpus); "": all. See kernel.CPULimits.
	CPUQuota, CPUPeriod int64
	CpusetCpus          string

	// Prepare runs after the file systems are mounted and before the first
	// process starts (image builds add their mounts here). It is not
	// passed to a shim process (see package shim).
	Prepare func(c *Container) error `json:"-"`
	// HostPorts is kernel.Kernel.HostPorts.
	HostPorts func(dst netip.AddrPort) func(net.Conn) `json:"-"`
	// OnSighting is kernel.Kernel.OnSighting.
	OnSighting func(kernel.Sighting) `json:"-"`
	// OnBurst is kernel.Kernel.OnBurst.
	OnBurst func(kernel.Burst) `json:"-"`
	// NewTap is kernel.Kernel.NewTap.
	NewTap func(from netip.Addr) kernel.Tap `json:"-"`
	// DefaultEnv is for variables that neither the image nor Env sets.
	DefaultEnv []string

	// Init: kernel.Kernel.InitReaps (docker run --init).
	Init bool `json:",omitempty"`
	// PidsLimit: kernel.Kernel.PidsLimit.
	PidsLimit int `json:",omitempty"`
	// Rlimits are the initial resource limits of all processes (--ulimit).
	Rlimits map[int][2]uint64 `json:",omitempty"`
	// Groups are supplementary groups of all processes, by name or ID
	// (--group-add).
	Groups []string `json:",omitempty"`
	// Sysctls: kernel.Kernel.Sysctls.
	Sysctls map[string]string `json:",omitempty"`
	// DNS, DNSSearch and DNSOptions go into /etc/resolv.conf; the servers
	// also answer the queries that the DNS server of a container network
	// forwards.
	DNS        []string `json:",omitempty"`
	DNSSearch  []string `json:",omitempty"`
	DNSOptions []string `json:",omitempty"`
	// DirectDNS puts the DNS servers into /etc/resolv.conf also on a network,
	// rather than its DNS server, as on Docker's default network.
	DirectDNS bool `json:",omitempty"`
	// HostNetwork: kernel.NetConfig.HostNetwork (docker run --network host).
	HostNetwork string `json:",omitempty"`
	// ReadOnly makes the root file system read-only; mounts stay as they are.
	ReadOnly bool `json:",omitempty"`
	// ShmSize: kernel.Kernel.ShmSize; 0 means DefaultShmSize, as in Docker.
	ShmSize int64 `json:",omitempty"`
	// Tmpfs are file systems in memory, empty at each start.
	Tmpfs []Tmpfs `json:",omitempty"`

	Stdin      io.Reader `json:"-"`
	Stdout     io.Writer `json:"-"`
	Stderr     io.Writer `json:"-"`
	Rows, Cols uint16
}

type Container struct {
	ID     string
	Spec   Spec
	Dir    string
	Root   *vfs.Inode
	K      *kernel.Kernel
	M      *vm.Machine
	TTY    *kernel.TTY
	Init   *kernel.Process
	layers []*os.File
	store  string // image store root (selects the shared page cache)

	unwatch []func() // stop following changes of bind mounts by Windows programs

	mountpoints []*vfs.Inode // of bind mounts
}

// NewID returns a random ID as Docker has them: 64 hex digits.
func NewID() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// layerID is the store-wide id of a layer for the shared page cache: the
// first 64 bits of its diff ID.
func layerID(diffID string) uint64 {
	h := strings.TrimPrefix(diffID, "sha256:")
	if len(h) < 16 {
		return 0
	}
	v, err := strconv.ParseUint(h[:16], 16, 64)
	if err != nil {
		return 0
	}
	return v
}

// Create builds the root file system from the image layers.
func Create(store *image.Store, id string, spec Spec) (*Container, error) {
	dir := filepath.Join(store.Root, "containers", id)
	// MemFS keeps the writable layer in host memory (vfs.MemData) instead of a
	// host directory, so file and copy-up writes never touch disk and vanish
	// when the container stops. Good for throwaway test runs (databases, etc.).
	upper := ""
	if !spec.MemFS {
		upper = filepath.Join(dir, "upper")
		if err := os.MkdirAll(upper, 0o755); err != nil {
			return nil, err
		}
	}
	c := &Container{ID: id, Spec: spec, Dir: dir, store: store.Root}
	root := vfs.NewDir(vfs.NewFS(upper), 0o755)
	for _, diff := range spec.Image.Config.RootFS.DiffIDs {
		f, err := os.Open(store.LayerPath(diff))
		if err != nil {
			c.closeLayers()
			return nil, fmt.Errorf("layer %s: %w", diff, err)
		}
		c.layers = append(c.layers, f)
		if err := vfs.ApplyLayerID(root, f, layerID(diff)); err != nil {
			c.closeLayers()
			return nil, fmt.Errorf("apply layer %s: %w", diff, err)
		}
	}
	c.Root = root
	return c, nil
}

// treePath is where Save puts the tree of the root file system.
func treePath(dir string) string { return filepath.Join(dir, "tree") }

// Save writes the tree of the stopped container's root file system, for Open.
func (c *Container) Save() error {
	layers := make([]io.ReaderAt, len(c.layers))
	for i, f := range c.layers {
		layers[i] = f
	}
	var b bytes.Buffer
	if err := vfs.SaveRoot(&b, c.Root, layers); err != nil {
		return err
	}
	return image.WriteFile(treePath(c.Dir), b.Bytes())
}

// Open is Create for a container that may have run before: it continues with
// the files as of the last Save.
func Open(store *image.Store, id string, spec Spec) (_ *Container, err error) {
	dir := filepath.Join(store.Root, "containers", id)
	upper := filepath.Join(dir, "upper")
	f, err := os.Open(treePath(dir))
	if os.IsNotExist(err) || err == nil && spec.MemFS {
		f.Close()
		// Without a tree nothing refers to these files.
		if err := os.RemoveAll(upper); err != nil {
			return nil, err
		}
		return Create(store, id, spec)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := &Container{ID: id, Spec: spec, Dir: dir, store: store.Root}
	defer func() {
		if err != nil {
			c.closeLayers()
		}
	}()
	var layers []io.ReaderAt
	for _, diff := range spec.Image.Config.RootFS.DiffIDs {
		lf, err := os.Open(store.LayerPath(diff))
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", diff, err)
		}
		c.layers = append(c.layers, lf)
		layers = append(layers, lf)
	}
	if err := os.MkdirAll(upper, 0o755); err != nil {
		return nil, err
	}
	if c.Root, err = vfs.LoadRoot(bufio.NewReaderSize(f, 1<<20), upper, layers); err != nil {
		return nil, fmt.Errorf("files of the container: %w", err)
	}
	return c, nil
}

// boot creates the VM and kernel on the container's root.
func (c *Container) boot() error {
	spec := &c.Spec
	if spec.GPU && !kernel.GPUSupported {
		return errors.New("GPU devices are not supported on this OS yet")
	}
	if spec.GPU {
		if err := kernel.InitGPU(); err != nil {
			return err
		}
	}
	vcpus := defaultVCPUs()
	if n, err := strconv.Atoi(os.Getenv("BACON_VCPUS")); err == nil && n > 0 {
		vcpus = uint32(n) // for testing: few VPs force threads to share them
	}
	m, err := vm.NewMachine(vm.Config{RAM: spec.RAM, VCPU: vcpus, Shared: pcache.Default(c.store), XlateCache: xlateCache(c.store)})
	if err != nil {
		return err
	}
	c.M = m
	k, err := kernel.NewKernel(m, c.Root)
	if err != nil {
		c.shutdownVM()
		return err
	}
	c.K = k
	if k.CPU, err = spec.cpuLimits(); err != nil {
		c.shutdownVM()
		return err
	}
	k.Trace = spec.Trace
	k.Events = c.events()
	k.TraceFaults = os.Getenv("BACON_TRACE_FAULTS") != ""
	if spec.Hostname != "" {
		k.Hostname = spec.Hostname
	} else {
		k.Hostname = c.ID[:12]
	}
	k.GPU = spec.GPU
	k.Audio = spec.Audio
	k.HostPorts, k.OnSighting, k.OnBurst, k.NewTap = spec.HostPorts, spec.OnSighting, spec.OnBurst, spec.NewTap
	k.Video = spec.Video
	k.ShmSize = spec.shmSize()
	c.configure()
	k.SetupMounts()
	for port, addr := range spec.Publish {
		k.NetConfig().Publish[port] = addr
	}
	for port, addr := range spec.PublishUDP {
		k.NetConfig().PublishUDP[port] = addr
	}
	if err := c.mountBinds(); err != nil {
		c.shutdownVM()
		return err
	}
	if err := c.mountTmpfs(); err != nil {
		c.shutdownVM()
		return err
	}
	if err := c.setupAudio(); err != nil {
		c.shutdownVM()
		return fmt.Errorf("audio: %w", err)
	}
	if spec.Network != nil {
		if err := k.JoinNetwork(spec.Network); err != nil {
			c.shutdownVM()
			return err
		}
	}
	c.writeEtc()
	k.NetConfig().Isolated = spec.NoNetwork
	if spec.Prepare != nil {
		if err := spec.Prepare(c); err != nil {
			c.shutdownVM()
			return err
		}
	}
	// Last: the files above go onto the root first. Mounts keep their own
	// mode, as in Docker.
	c.Root.FS.ReadOnly = spec.ReadOnly
	return nil
}

// configure sets what the spec asks of the kernel, at a start and after a
// restore.
func (c *Container) configure() {
	k, spec := c.K, &c.Spec
	k.PidsLimit, k.InitReaps, k.Sysctls = spec.PidsLimit, spec.Init, spec.Sysctls
	k.NetConfig().HostNetwork = spec.HostNetwork
	k.NetConfig().DNSServers = nil
	for _, s := range spec.DNS {
		if a, err := netip.ParseAddr(s); err == nil {
			k.NetConfig().DNSServers = append(k.NetConfig().DNSServers, a)
		}
	}
}

// mountTmpfs mounts the file systems in memory of the spec.
func (c *Container) mountTmpfs() error {
	for _, t := range c.Spec.Tmpfs {
		if path.Clean("/"+t.Path) == "/" {
			continue // Spec.MemFS
		}
		mp, err := c.MkdirAll(t.Path)
		if err != nil {
			return fmt.Errorf("tmpfs %s: %w", t.Path, err)
		}
		mode := t.Mode & 0o7777
		if mode == 0 {
			mode = 0o1777
		}
		d := vfs.NewDir(vfs.NewFS(""), mode)
		d.FS.Limit, d.FS.Root = t.Size, d
		vfs.Mount(mp, d)
		c.mountpoints = append(c.mountpoints, mp)
		if c.K != nil {
			if c.K.Tmpfs == nil {
				c.K.Tmpfs = map[string]*vfs.FS{}
			}
			c.K.Tmpfs[path.Clean("/"+t.Path)] = d.FS
		}
	}
	return nil
}

// findTmpfs fills kernel.Kernel.Tmpfs of a restored copy, whose tmpfs
// mounts came with the checkpoint, sizes included.
func (c *Container) findTmpfs() {
	w := vfs.Walker{Root: c.Root}
	for _, t := range c.Spec.Tmpfs {
		p := path.Clean("/" + t.Path)
		if p == "/" {
			continue
		}
		if d, err := w.Lookup(c.Root, p, true); err == nil && d.FS != c.Root.FS {
			if c.K.Tmpfs == nil {
				c.K.Tmpfs = map[string]*vfs.FS{}
			}
			c.K.Tmpfs[p] = d.FS
		}
	}
}

// findVolumes makes the bind mounts of a restored copy that keep the owners
// and modes of their files (Bind.Meta) do that again: the tree came with the
// checkpoint, without them.
func (c *Container) findVolumes() {
	w := vfs.Walker{Root: c.Root}
	for _, b := range c.Spec.Binds {
		if b.Meta == "" {
			continue
		}
		p := path.Clean("/" + b.Guest)
		dir, err := w.Lookup(c.Root, path.Dir(p), true)
		if err != nil {
			continue
		}
		mp := dir.Child(path.Base(p))
		if mp == nil || mp.Mounted == nil || mp.Mounted.Host != vfs.Resolve(b.Host) {
			continue
		}
		m, err := vfs.LoadVolumeMeta(b.Meta, b.Host)
		if err != nil {
			continue
		}
		mp.Mounted.FS.Meta = m // not Apply: the tree has them already
		c.mountpoints = append(c.mountpoints, mp)
	}
}

// events says how the event log names the container.
func (c *Container) events() winevent.Container {
	e := winevent.Container{Name: c.Spec.Name, ID: c.ID[:min(12, len(c.ID))], Image: c.Spec.ImageName}
	if e.Name == "" {
		e.Name = e.ID
	}
	return e
}

func (c *Container) closeLayers() {
	for _, f := range c.layers {
		f.Close()
	}
	c.layers = nil
}

func (c *Container) shutdownVM() {
	for _, stop := range c.unwatch {
		stop()
	}
	c.unwatch = nil
	c.unmountBinds()
	if c.M != nil {
		if c.K != nil {
			c.K.CloseAudio()
			c.K.CloseVideo()
			c.K.NetConfig().CloseNetwork()
		}
		c.M.Close()
		c.M = nil
	}
}

// Stop kills all processes and tears down the VM (the file system stays).
func (c *Container) Stop() {
	if c.M != nil && c.K != nil && c.K.Running() { // no VM: it failed to boot
		c.K.Kill()
		c.K.Wait()
	}
	c.shutdownVM()
}

// Close releases everything.
func (c *Container) Close() {
	c.Stop()
	c.closeLayers()
}

// Remove deletes the container's writable layer.
func (c *Container) Remove() {
	if c.Root != nil {
		c.Root.FS.RemoveFiles()
	}
	os.RemoveAll(c.Dir)
}

// Checkpoint writes the running container's state for a copy, container
// newID, for Restore (forkPaths: on Linux and macOS in c's own directories, which
// TakeFork moves into place). c is paused while it
// is written, then continues. Its writable layer on disk is copied into the
// copy's directory meanwhile; an in-memory one goes into the checkpoint.
//
// On Windows it returns a handle of the checkpoint file that stays open, for
// Restore in the copy's process (see ckfile_windows.go); else 0. A handle
// that is not handed on must be closed with CloseCheckpoint.
func (c *Container) Checkpoint(store *image.Store, newID string) (keep uintptr, err error) {
	if c.K == nil || !c.K.Running() {
		return 0, fmt.Errorf("container %s is not running", c.ID[:12])
	}
	dir, ckPath := forkPaths(store, c.ID, newID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(ckPath), 0o700); err != nil {
		return 0, err
	}
	upper, as := map[string]string{}, map[string]string{}
	if !c.Spec.MemFS {
		u := filepath.Join(dir, "upper")
		if err := os.MkdirAll(u, 0o755); err != nil {
			return 0, err
		}
		upper[filepath.Join(c.Dir, "upper")] = u
		// Where it is after TakeFork.
		as[u] = filepath.Join(store.Root, "containers", newID, "upper")
	}
	layers := map[io.ReaderAt]string{}
	for _, f := range c.layers {
		layers[f] = f.Name()
	}
	f, err := createCheckpoint(ckPath)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err == nil {
			keep = keepCheckpoint(f)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			CloseCheckpoint(keep)
			keep = 0
			os.Remove(f.Name())
		}
	}()
	return 0, c.K.Checkpoint(f, kernel.CheckpointOptions{
		Upper: upper, UpperAs: as, Layers: layers, TTY: c.TTY,
		Output: func(w io.Writer) int {
			switch {
			case sameWriter(w, c.Spec.Stdout):
				return kernel.OutputStdout
			case sameWriter(w, c.Spec.Stderr):
				return kernel.OutputStderr
			}
			return kernel.OutputNone // exec sessions: not carried over
		},
	})
}

// Restore creates container id from the checkpoint Checkpoint wrote for it,
// and runs it: it continues from the state of the checkpointed container.
// spec gives what the copy does differently (published ports, output
// streams); its image must be the checkpointed container's. The checkpoint
// file is removed. ck is the open checkpoint file if the process has it
// (Checkpoint), else nil; Restore closes it.
func Restore(store *image.Store, id string, spec Spec, ck *os.File) (_ *Container, err error) {
	path := CheckpointPath(store, id)
	f := ck
	if f == nil {
		if f, err = os.Open(path); err != nil {
			return nil, err
		}
	}
	defer removeCheckpoint(f, path)
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	cp, err := kernel.OpenCheckpoint(f, fi.Size())
	if err != nil {
		return nil, err
	}
	c := &Container{ID: id, Spec: spec, Dir: filepath.Join(store.Root, "containers", id), store: store.Root}
	defer func() {
		if err != nil {
			c.Close()
		}
	}()
	layers := map[string]io.ReaderAt{}
	for _, diff := range spec.Image.Config.RootFS.DiffIDs {
		lf, err := os.Open(store.LayerPath(diff))
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", diff, err)
		}
		c.layers = append(c.layers, lf)
		layers[lf.Name()] = lf
	}
	m, err := vm.NewMachine(vm.Config{RAM: cp.RAM(), VCPU: cp.VCPUs(), Shared: pcache.Default(c.store), XlateCache: xlateCache(c.store)})
	if err != nil {
		return nil, err
	}
	c.M = m
	outs := map[int]io.Writer{kernel.OutputStdout: spec.Stdout, kernel.OutputStderr: spec.Stderr}
	o := kernel.RestoreOptions{
		Machine: m, Layers: layers, Publish: spec.Publish, PublishUDP: spec.PublishUDP, Outputs: outs, Trace: spec.Trace,
		Events: c.events(),
	}
	o.Network = spec.Network
	r, err := cp.Restore(o)
	if err != nil {
		return nil, err
	}
	c.K, c.Root, c.Init, c.TTY = r.K, r.K.Root, r.Init, r.TTY
	if spec.CPUQuota != 0 || spec.CPUPeriod != 0 || spec.CpusetCpus != "" {
		if c.K.CPU, err = spec.cpuLimits(); err != nil { // the copy's own limits
			return nil, err
		}
	}
	c.K.HostPorts, c.K.OnSighting, c.K.OnBurst, c.K.NewTap = spec.HostPorts, spec.OnSighting, spec.OnBurst, spec.NewTap
	c.K.ShmSize = spec.shmSize()
	c.configure()
	c.findTmpfs()
	c.findVolumes()
	if spec.Network != nil {
		if err := c.K.JoinNetwork(spec.Network); err != nil {
			return nil, err
		}
		c.writeEtc() // the address is another one
	}
	r.Start()
	for _, b := range spec.Binds {
		c.rewatch(b)
	}
	return c, nil
}

// Limits are the limits of a running container that can change (docker
// update): fields of Spec.
type Limits struct {
	CPUQuota, CPUPeriod int64
	CpusetCpus          string
	PidsLimit           int
}

// SetLimits changes the limits of the running container and its spec. The
// memory cannot change: it is the RAM of the machine.
func (c *Container) SetLimits(l Limits) error {
	spec := c.Spec
	spec.CPUQuota, spec.CPUPeriod, spec.CpusetCpus, spec.PidsLimit = l.CPUQuota, l.CPUPeriod, l.CpusetCpus, l.PidsLimit
	cpu, err := spec.cpuLimits()
	if err != nil {
		return err
	}
	c.Spec.CPUQuota, c.Spec.CPUPeriod, c.Spec.CpusetCpus, c.Spec.PidsLimit = l.CPUQuota, l.CPUPeriod, l.CpusetCpus, l.PidsLimit
	c.K.SetCPULimits(cpu)
	c.K.SetPidsLimit(l.PidsLimit)
	return nil
}

// DefaultShmSize is the size of /dev/shm without docker run --shm-size, as
// in Docker.
const DefaultShmSize = 64 << 20

// shmSize is the size of /dev/shm.
func (spec *Spec) shmSize() int64 {
	if spec.ShmSize > 0 {
		return spec.ShmSize
	}
	return DefaultShmSize
}

// cpuLimits returns the CPU limits that the kernel shows in its cgroup.
func (spec *Spec) cpuLimits() (kernel.CPULimits, error) {
	l := kernel.CPULimits{Quota: spec.CPUQuota, Period: spec.CPUPeriod}
	if spec.CpusetCpus != "" {
		cpus, err := kernel.ParseCPUList(spec.CpusetCpus)
		if err != nil {
			return l, err
		}
		if n := runtime.NumCPU(); cpus[len(cpus)-1] >= n {
			return l, fmt.Errorf("requested CPUs are not available - requested %s, available: 0-%d", spec.CpusetCpus, n-1)
		}
		l.Cpus = cpus
	}
	return l, nil
}

// rewatch follows the bind mount b of a restored container again.
func (c *Container) rewatch(b Bind) {
	w := vfs.Walker{Root: c.Root}
	n, err := w.Lookup(c.Root, b.Guest, true)
	if err != nil || n.Host == "" {
		return // unmounted or covered
	}
	if n.IsDir() {
		c.watch(n, "")
		return
	}
	parent, err := vfs.NewHostDir(filepath.Dir(n.Host))
	if err != nil {
		return
	}
	parent.FS = n.FS
	name := filepath.Base(n.Host)
	parent.SetChild(name, n)
	c.watch(parent, name)
}

// sameWriter compares two writers, also ones of types that are not
// comparable.
func sameWriter(a, b io.Writer) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a != nil && a == b
}

func (c *Container) mountBinds() error {
	// Volumes get the files of the image first, before other mounts can
	// cover them (a bind mount of /app and a volume at /app/node_modules).
	filled := map[int]*vfs.Inode{}
	for i, b := range c.Spec.Binds {
		if !b.CopyUp {
			continue
		}
		src, err := vfs.NewHostDir(vfs.Resolve(b.Host))
		if err != nil {
			continue // not a directory: bind reports it
		}
		if err := c.copyUp(b, src); err != nil {
			return fmt.Errorf("copy the files of the image at %s into the volume: %w", b.Guest, err)
		}
		filled[i] = src
	}
	for _, i := range mountOrder(c.Spec.Binds) {
		if err := c.bind(c.Spec.Binds[i], filled[i]); err != nil {
			return err
		}
	}
	return nil
}

// mountOrder sorts mounts like Docker: a directory comes before what is mounted
// below it, which it would hide otherwise.
// It returns the indexes of binds in that order.
func mountOrder(binds []Bind) []int {
	depth := func(b Bind) int { return strings.Count(path.Clean("/"+b.Guest), "/") }
	out := make([]int, len(binds))
	for i := range out {
		out[i] = i
	}
	slices.SortStableFunc(out, func(a, b int) int { return depth(binds[a]) - depth(binds[b]) })
	return out
}

func (c *Container) unmountBinds() {
	for _, mp := range c.mountpoints {
		if top := mp.Mounted; top != nil && top.FS.Meta != nil {
			if err := top.FS.Meta.Save(top); err != nil {
				fmt.Fprintf(os.Stderr, "bacon: the owners and modes of the files in %s are not kept: %v\n", top.FS.Meta.Root, err)
			}
		}
		vfs.Unmount(mp)
	}
	c.mountpoints = nil
}

// keepMeta makes the bind mount top keep the owners and modes of its files
// in b.Meta.
func keepMeta(b Bind, top *vfs.Inode) {
	if b.Meta == "" {
		return
	}
	m, err := vfs.LoadVolumeMeta(b.Meta, b.Host)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bacon: the owners and modes of the files in %s are lost: %v\n", b.Host, err)
		return
	}
	top.FS.Meta = m
	m.Apply(top)
}

// bind mounts b; src is its directory if mountBinds made it already.
func (c *Container) bind(b Bind, src *vfs.Inode) error {
	b.Host = vfs.Resolve(b.Host) // a link to a file, too, mounts the file
	var err error
	if src == nil {
		src, err = vfs.NewHostDir(b.Host)
	}
	if err != nil {
		// Single-file binds: mount the parent directory's file node.
		fi, serr := os.Stat(b.Host)
		if serr != nil {
			return fmt.Errorf("bind %s: %w", b.Host, serr)
		}
		if fi.IsDir() {
			return fmt.Errorf("bind %s: %v", b.Host, err)
		}
		return c.bindFile(b)
	}
	src.FS.ReadOnly = b.ReadOnly
	if !b.OwnerOnly {
		src.ShareHost()
	}
	keepMeta(b, src)
	mp, err := c.MkdirAll(b.Guest)
	if err != nil {
		return fmt.Errorf("bind target %s: %w", b.Guest, err)
	}
	vfs.Mount(mp, src)
	c.mountpoints = append(c.mountpoints, mp)
	c.watch(src, "")
	return nil
}

// copyUp fills the empty volume dir with the files that the container has at
// b.Guest, as Docker does when a volume is mounted for the first time: with
// their modes, owners, links and extended attributes, as far as the volume
// keeps them.
func (c *Container) copyUp(b Bind, dir *vfs.Inode) error {
	if ents, err := os.ReadDir(b.Host); err != nil || len(ents) > 0 {
		return nil
	}
	w := vfs.Walker{Root: c.Root}
	n, err := w.Lookup(c.Root, b.Guest, true)
	if err != nil || !n.IsDir() {
		return nil // nothing there
	}
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := vfs.Export(tw, n, ".")
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	err = vfs.Import(vfs.Walker{Root: dir}, dir, pr, vfs.ImportOptions{})
	pr.CloseWithError(err)
	return err
}

// watch makes the container see changes by Windows programs in the bind mount
// src, or of only one file in it.
func (c *Container) watch(src *vfs.Inode, only string) {
	if c.M == nil {
		return // mounted only to copy files
	}
	stop, err := vfs.WatchHost(src, only, c.K.HostChanged)
	if err != nil {
		// Not every network file system can do it.
		c.K.Unsupported("following changes of " + src.Host)
		return
	}
	c.unwatch = append(c.unwatch, stop)
}

func (c *Container) bindFile(b Bind) error {
	dirPath, name := path.Split(path.Clean(b.Guest))
	dir, err := c.MkdirAll(dirPath)
	if err != nil {
		return err
	}
	parent, err := vfs.NewHostDir(filepath.Dir(b.Host))
	if err != nil {
		return err
	}
	parent.FS.ReadOnly = b.ReadOnly
	if !b.OwnerOnly {
		parent.ShareHost()
	}
	n := parent.Child(filepath.Base(b.Host))
	if n == nil {
		return fmt.Errorf("bind %s: not found", b.Host)
	}
	dir.SetChild(name, n)
	c.watch(parent, filepath.Base(b.Host))
	return nil
}

// MkdirAll returns the directory at p, creating missing ones.
func (c *Container) MkdirAll(p string) (*vfs.Inode, error) {
	w := vfs.Walker{Root: c.Root}
	cur := c.Root
	for _, part := range strings.Split(path.Clean("/"+p), "/") {
		if part == "" {
			continue
		}
		next, err := w.Lookup(cur, part, true)
		if err != nil {
			next, err = cur.Create(part, linux.S_IFDIR|0o755, 0, 0)
			if err != nil {
				return nil, err
			}
		}
		if !next.IsDir() {
			return nil, linux.ENOTDIR
		}
		cur = next
	}
	return cur, nil
}

func (c *Container) writeEtc() {
	k := c.K
	c.MkdirAll("/etc")
	n := k.NetConfig()
	hosts := "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n" +
		n.IP.String() + "\t" + k.Hostname + "\n" + n.Gateway.String() + "\thost.docker.internal\n"
	if k.HostPorts != nil {
		hosts += kernel.RelayAddr.String() + "\t" + kernel.RelayName + "\n"
	}
	for _, h := range c.Spec.ExtraHosts {
		hosts += extraHost(h, n.Gateway.String())
	}
	resolv := resolvConf(c.Spec.Network != nil && !(c.Spec.DirectDNS && len(c.Spec.DNS) > 0), c.Spec.DNS, c.Spec.DNSSearch, c.Spec.DNSOptions, hostos.HostDNS())
	// A read-only root (restored from a checkpoint) gets them too.
	ro := c.Root.FS.ReadOnly
	c.Root.FS.ReadOnly = false
	defer func() { c.Root.FS.ReadOnly = ro }()
	for p, text := range map[string]string{"/etc/hosts": hosts, "/etc/hostname": k.Hostname + "\n", "/etc/resolv.conf": resolv} {
		// A file of the user that is mounted there must not be overwritten.
		if !slices.ContainsFunc(c.Spec.Binds, func(b Bind) bool { return path.Clean(b.Guest) == p }) {
			k.WriteFile(p, []byte(text), 0o644)
		}
	}
}

// resolvConf is /etc/resolv.conf. A container on a network asks the DNS
// server of the network, which forwards to the servers of the container (dns)
// or else of the host, as in Docker. As in Docker, the search domains are the
// host's unless the container has its own.
func resolvConf(onNetwork bool, dns, search, opts []string, host hostos.DNS) string {
	text := ""
	switch {
	case onNetwork:
		text = "nameserver " + kernel.DNSAddr.String() + "\n"
	case len(dns) > 0:
		for _, a := range dns {
			text += "nameserver " + a + "\n"
		}
	default:
		// The guest asks these itself: only servers on port 53 that are not
		// the host's loopback (which would be the container's), as Docker
		// leaves out 127.0.0.53.
		n := 0
		for _, a := range host.Servers {
			if a.Port() == 53 && !a.Addr().IsLoopback() && a.Addr().Zone() == "" && n < 3 {
				text += "nameserver " + a.Addr().String() + "\n"
				n++
			}
		}
		if n == 0 {
			for _, a := range kernel.DNSServers {
				text += "nameserver " + a.String() + "\n"
			}
		}
	}
	if len(search) == 0 {
		search = host.Search
	}
	if len(search) > 0 {
		text += "search " + strings.Join(search, " ") + "\n"
	}
	if len(opts) > 0 {
		text += "options " + strings.Join(opts, " ") + "\n"
	}
	return text
}

// extraHost is the line in /etc/hosts for NAME:IP (docker run --add-host). The
// IP "host-gateway" is the address of the host.
func extraHost(h, gateway string) string {
	name, ip, ok := strings.Cut(h, ":")
	if !ok || name == "" {
		return ""
	}
	if ip == "host-gateway" {
		ip = gateway
	}
	return strings.Trim(ip, "[]") + "\t" + name + "\n"
}

// Argv computes the command line from the spec and image.
func (c *Container) Argv() []string {
	cfg := c.Spec.Image.Config.Config
	ep := cfg.Entrypoint
	if c.Spec.EntrypointSet {
		ep = c.Spec.Entrypoint
	}
	cmd := cfg.Cmd
	if len(c.Spec.Cmd) > 0 || c.Spec.EntrypointSet {
		cmd = c.Spec.Cmd
	}
	return append(append([]string{}, ep...), cmd...)
}

func (c *Container) env(extra []string, tty bool) []string {
	env := map[string]string{}
	var order []string
	set := func(kv string) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			if hv, ok := os.LookupEnv(k); ok {
				v = hv
			} else {
				return
			}
		}
		if _, exists := env[k]; !exists {
			order = append(order, k)
		}
		env[k] = v
	}
	set("PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	for _, kv := range append(slices.Clone(c.Spec.DefaultEnv), c.Spec.Image.Config.Config.Env...) {
		set(kv)
	}
	set("HOSTNAME=" + c.K.Hostname)
	if tty {
		set("TERM=xterm")
	}
	if c.Spec.Audio != kernel.AudioNone {
		set("PULSE_SERVER=unix:" + kernel.PulseSocket)
	}
	for _, kv := range c.Spec.Env {
		set(kv)
	}
	for _, kv := range extra {
		set(kv)
	}
	if _, ok := env["HOME"]; !ok {
		set("HOME=/root")
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+env[k])
	}
	return out
}

// resolveUser maps "name", "uid", "uid:gid", "name:group" using the
// container's /etc/passwd and /etc/group.
func (c *Container) resolveUser(u string) (uint32, uint32, string, error) {
	if u == "" {
		return 0, 0, "/root", nil
	}
	user, group, _ := strings.Cut(u, ":")
	uid, gid := uint32(0), uint32(0)
	home := "/"
	found := false
	if n, err := strconv.Atoi(user); err == nil {
		uid = uint32(n)
		found = true
	}
	c.readEtc("/etc/passwd", func(f []string) {
		if len(f) < 7 {
			return
		}
		id, _ := strconv.Atoi(f[2])
		g, _ := strconv.Atoi(f[3])
		if f[0] == user || (found && uint32(id) == uid) {
			uid, gid, home = uint32(id), uint32(g), f[5]
			found = true
		}
	})
	if !found {
		return 0, 0, "", fmt.Errorf("unable to find user %s", user)
	}
	if group != "" {
		if n, err := strconv.Atoi(group); err == nil {
			gid = uint32(n)
		} else {
			ok := false
			c.readEtc("/etc/group", func(f []string) {
				if len(f) >= 3 && f[0] == group {
					g, _ := strconv.Atoi(f[2])
					gid, ok = uint32(g), true
				}
			})
			if !ok {
				return 0, 0, "", fmt.Errorf("unable to find group %s", group)
			}
		}
	}
	return uid, gid, home, nil
}

// groups returns the IDs of groups given by name or ID.
func (c *Container) groups(names []string) ([]uint32, error) {
	var out []uint32
	for _, g := range names {
		if n, err := strconv.ParseUint(g, 10, 32); err == nil {
			out = append(out, uint32(n))
			continue
		}
		found := false
		c.readEtc("/etc/group", func(f []string) {
			if len(f) >= 3 && f[0] == g && !found {
				if n, err := strconv.ParseUint(f[2], 10, 32); err == nil {
					out, found = append(out, uint32(n)), true
				}
			}
		})
		if !found {
			return nil, fmt.Errorf("unable to find group %s", g)
		}
	}
	return out, nil
}

func (c *Container) readEtc(p string, fn func([]string)) {
	w := vfs.Walker{Root: c.Root}
	n, err := w.Lookup(c.Root, p, true)
	if err != nil || n.Data == nil {
		return
	}
	b := make([]byte, n.Size())
	n.Data.ReadAt(b, 0)
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		fn(strings.Split(sc.Text(), ":"))
	}
}

// Start boots the VM and launches the container's init process.
func (c *Container) Start() error {
	argv := c.Argv()
	if len(argv) == 0 {
		return fmt.Errorf("no command specified")
	}
	if err := c.boot(); err != nil {
		return err
	}
	wd := c.Spec.WorkingDir
	if wd == "" {
		wd = c.Spec.Image.Config.Config.WorkingDir
	}
	p, tty, err := c.spawn(ExecSpec{
		Argv: argv, Env: c.Spec.Env, WorkingDir: wd, User: c.defaultUser(), TTY: c.Spec.TTY,
		Stdin: c.Spec.Stdin, Stdout: c.Spec.Stdout, Stderr: c.Spec.Stderr, Rows: c.Spec.Rows, Cols: c.Spec.Cols,
	})
	if err != nil {
		c.shutdownVM()
		return err
	}
	c.Init, c.TTY = p, tty
	return nil
}

// ExecSpec describes a process to start in a running container.
type ExecSpec struct {
	Argv       []string
	Env        []string
	WorkingDir string
	User       string
	TTY        bool
	// Privileged gives the process all capabilities (docker exec
	// --privileged).
	Privileged bool      `json:",omitempty"`
	Stdin      io.Reader `json:"-"`
	Stdout     io.Writer `json:"-"`
	Stderr     io.Writer `json:"-"`
	Rows, Cols uint16
}

// Exec starts an additional process (docker exec).
func (c *Container) Exec(e ExecSpec) (*kernel.Process, *kernel.TTY, error) {
	if c.K == nil || !c.K.Running() {
		return nil, nil, fmt.Errorf("container %s is not running", c.ID[:12])
	}
	if e.User == "" {
		e.User = c.defaultUser()
	}
	if e.WorkingDir == "" {
		e.WorkingDir = c.Spec.WorkingDir
		if e.WorkingDir == "" {
			e.WorkingDir = c.Spec.Image.Config.Config.WorkingDir
		}
	}
	return c.spawn(e)
}

// defaultUser is the -u option, else the image's USER.
func (c *Container) defaultUser() string {
	if c.Spec.User != "" {
		return c.Spec.User
	}
	return c.Spec.Image.Config.Config.User
}

func (c *Container) spawn(e ExecSpec) (*kernel.Process, *kernel.TTY, error) {
	if len(e.Argv) == 0 {
		return nil, nil, fmt.Errorf("no command specified")
	}
	uid, gid, home, err := c.resolveUser(e.User)
	if err != nil {
		return nil, nil, err
	}
	env := c.env(e.Env, e.TTY)
	hasHome := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			hasHome = true
		}
	}
	if !hasHome || (uid != 0 && containsKV(env, "HOME=/root")) {
		env = replaceKV(env, "HOME", home)
	}
	wd := e.WorkingDir
	if wd == "" {
		wd = "/"
	} else {
		c.MkdirAll(wd)
	}
	argv := e.Argv
	exe := argv[0]
	if !strings.Contains(exe, "/") {
		exe = c.lookPath(exe, env)
	}
	o := kernel.SpawnOptions{Path: exe, Argv: argv, Envp: env, Cwd: wd, UID: uid, GID: gid,
		Caps: kernel.DefaultCaps, NoNewPrivs: c.Spec.NoNewPrivs, Rlimits: c.Spec.Rlimits}
	if c.Spec.Caps != nil {
		o.Caps = *c.Spec.Caps
	}
	if e.Privileged {
		o.Caps, _ = kernel.ContainerCaps(true, nil, nil)
	}
	if o.Groups, err = c.groups(c.Spec.Groups); err != nil {
		return nil, nil, err
	}
	var tty *kernel.TTY
	if e.TTY {
		in := e.Stdin
		if in == nil {
			in = blockingReader{}
		}
		tty = kernel.NewTTY(in, e.Stdout, e.Rows, e.Cols)
		f, err := c.K.NewTTYFile(tty, uid)
		if err != nil {
			return nil, nil, err
		}
		o.Stdin, o.Stdout, o.Stderr = f, f.IncRef(), f.IncRef()
		o.TTY = tty
	} else {
		if e.Stdin != nil {
			o.Stdin = kernel.NewHostInput(e.Stdin)
		} else {
			o.Stdin = kernel.NewHostInput(strings.NewReader(""))
		}
		o.Stdout = kernel.NewHostOutput(e.Stdout)
		o.Stderr = kernel.NewHostOutput(e.Stderr)
	}
	p, err := c.K.Spawn(o)
	if err != nil {
		return nil, nil, fmt.Errorf("exec %s: %w", argv[0], err)
	}
	return p, tty, nil
}

// blockingReader never returns (a terminal with nothing attached).
type blockingReader struct{}

func (blockingReader) Read([]byte) (int, error) { select {} }

func containsKV(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

func replaceKV(env []string, k, v string) []string {
	out := env[:0:0]
	for _, e := range env {
		if !strings.HasPrefix(e, k+"=") {
			out = append(out, e)
		}
	}
	return append(out, k+"="+v)
}

func (c *Container) lookPath(name string, env []string) string {
	p := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			p = e[5:]
		}
	}
	w := vfs.Walker{Root: c.K.Root}
	for _, dir := range strings.Split(p, ":") {
		cand := path.Join(dir, name)
		if n, err := w.Lookup(c.K.Root, cand, true); err == nil && n.IsReg() && n.Mode&0o111 != 0 {
			return cand
		}
	}
	return name
}

// Wait blocks until init exits.
func (c *Container) Wait() int { return c.K.Wait() }

// xlateCache is where translations of programs are kept (vm.Config).
func xlateCache(root string) string { return filepath.Join(root, "cache", "xlate") }
