// Package container assembles a container (root file system, mounts,
// configuration) from an image and runs it on a kernel instance.
package container

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/layerfile"
	"github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/screen"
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
	// Populate fills an empty directory with the files that the image has at
	// Guest, as in a new Docker volume.
	Populate bool `json:",omitempty"`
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
	GPU         bool              // expose the host GPUs (/dev/dxg on Windows, a Vulkan render node elsewhere)
	NoGPU       string            // why an Android container has no GPU (AndroidGPU), for Kernel.Devices
	Publish     map[uint16]string // container TCP port -> host listen address
	PublishUDP  map[uint16]string // container UDP port -> host address to receive on
	MemFS       bool              // keep the writable layer in memory; discard on stop
	Audio       kernel.AudioMode  // set by AddDevice
	Video       bool              // set by AddDevice
	Cameras     bool              // the host's cameras; set by AddDevice
	Location    bool              // the host's location, for Android; set by AddDevice
	TimeZone    string            // Android's time zone (IANA's name), the host's; set by AndroidDevices
	ADBKeys     string            // the host adb's public key, for Android's adbd (/adb_keys); set by AndroidDevices
	Android     bool              // what Android expects of the kernel (binder, selinuxfs); set by AddDevice
	// Screen is the display, /dev/dri/card0 with /dev/input (set by
	// AddDevice); nil: none. Viewers find it by the container's ID
	// (screen.ServiceName).
	Screen *screen.Mode `json:",omitempty"`
	// OnFrame sees each frame shown on the screen (for tests).
	OnFrame   func(*screen.Frame) `json:"-"`
	NoNetwork bool                // only loopback
	// HostNetwork is the address of the host where the container's ports
	// are (docker run --network host): kernel.NetConfig.HostNetwork.
	HostNetwork string              `json:",omitempty"`
	Network     *kernel.NetworkSpec // other containers; nil = none
	Caps        *kernel.CapSet      // nil = kernel.DefaultCaps
	NoNewPrivs  bool

	Limits       kernel.Limits
	Rlimits      map[int][2]uint64 `json:",omitempty"` // see kernel.RlimitNumber
	ShmSize      uint64            `json:",omitempty"` // of /dev/shm, as programs see it; 0: 64 MB
	Sysctls      map[string]string `json:",omitempty"` // only what /proc/sys shows
	ReadOnlyRoot bool              `json:",omitempty"`
	Tmpfs        []Tmpfs           `json:",omitempty"`
	GroupAdd     []string          `json:",omitempty"` // names or IDs
	Init         bool              `json:",omitempty"` // see kernel.SpawnOptions.Init
	// DNS are servers for names outside the container network, instead of
	// kernel.DNSServers. The others go into /etc/resolv.conf.
	DNS                   []netip.Addr `json:",omitempty"`
	DNSSearch, DNSOptions []string     `json:",omitempty"`
	// DirectDNS puts DNS into /etc/resolv.conf even on a network, as on
	// Docker's default network, which has no DNS server.
	DirectDNS bool `json:",omitempty"`

	// Prepare runs after the file systems are mounted and before the first
	// process starts (image builds add their mounts here). It is not
	// passed to a shim process (see package shim).
	Prepare func(c *Container) error `json:"-"`
	// HostPorts is kernel.Kernel.HostPorts.
	HostPorts func(dst netip.AddrPort) func(net.Conn) `json:"-"`
	// DockerSockets are paths where the container finds a socket of the
	// Docker Engine API, which Docker answers.
	DockerSockets []string       `json:",omitempty"`
	Docker        func(net.Conn) `json:"-"`
	// LocationDial connects to the server for the host's location, with
	// Location (location.go).
	LocationDial func(net.Conn) `json:"-"`
	// CameraDial and MicDial connect to the server for the host's camera
	// and microphone (media.go); nil: the container's process opens them.
	CameraDial func(net.Conn) `json:"-"`
	MicDial    func(net.Conn) `json:"-"`
	// Privileged is docker run --privileged, besides Caps. HostDial is
	// kernel.Kernel.HostDial for such containers.
	Privileged bool                             `json:",omitempty"`
	HostDial   func(what string, conn net.Conn) `json:"-"`
	// OnSighting is kernel.Kernel.OnSighting.
	OnSighting func(kernel.Sighting) `json:"-"`
	// OnBurst is kernel.Kernel.OnBurst.
	OnBurst func(kernel.Burst) `json:"-"`
	// NewTap is kernel.Kernel.NewTap.
	NewTap func(from netip.Addr) kernel.Tap `json:"-"`
	// DefaultEnv is for variables that neither the image nor Env sets.
	DefaultEnv []string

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
	layers []*layerfile.File
	store  string // image store root (selects the shared page cache)

	unwatch []func() // stop following changes of bind mounts by Windows programs

	mountpoints []*vfs.Inode // of bind mounts

	screen *screen.Server // nil without Spec.Screen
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
		f, err := store.OpenLayer(diff)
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
		lf, err := store.OpenLayer(diff)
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
	if spec.Android {
		vcpus = max(vcpus, androidVCPUs)
	}
	if n, err := strconv.Atoi(os.Getenv("BACON_VCPUS")); err == nil && n > 0 {
		vcpus = uint32(n) // for testing: few VPs force threads to share them
	}
	if n := spec.Limits.NanoCPUs(); n > 0 {
		// As many threads run at once as there are processors.
		vcpus = min(vcpus, uint32((n+1e9-1)/1e9))
	}
	if c := spec.Limits.Cpus; c != 0 {
		vcpus = min(vcpus, uint32(bits.OnesCount64(c))) // --cpuset-cpus
	}
	c.setReadOnly(false) // after a run with ReadOnlyRoot
	m, err := vm.NewMachine(vm.Config{RAM: spec.RAM, VCPU: vcpus, Shared: pcache.Default(c.store, vm.CacheUnit()), XlateCache: xlateCache(c.store)})
	vm.DropToken() // before any guest code runs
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
	k.Trace = spec.Trace
	k.Events = c.events()
	k.TraceFaults = os.Getenv("BACON_TRACE_FAULTS") != ""
	if spec.Hostname != "" {
		k.Hostname = spec.Hostname
	} else {
		k.Hostname = c.ID[:12]
	}
	k.GPU, k.NoGPU = spec.GPU, spec.NoGPU
	k.Audio = spec.Audio
	k.HostPorts, k.OnSighting, k.OnBurst, k.NewTap = spec.HostPorts, spec.OnSighting, spec.OnBurst, spec.NewTap
	k.Video = spec.Video
	k.Cameras = spec.Cameras
	if spec.Cameras && spec.CameraDial != nil {
		k.CameraHost = cameraThrough{spec.CameraDial}
	}
	if spec.Audio == kernel.AudioAll && spec.MicDial != nil {
		k.MicHost = micThrough{spec.MicDial}
	}
	k.Location = spec.Location
	k.TimeZone = spec.TimeZone
	if spec.Location && spec.LocationDial != nil {
		k.HostLocation = dialLocation(spec.LocationDial)
	}
	k.Android = spec.Android
	if spec.Screen != nil {
		c.screen = screen.NewServer(*spec.Screen)
		c.screen.OnShow = spec.OnFrame
		c.screen.Devices = k.Devices
		k.Screen = c.screen
	}
	k.Limits, k.Conf = spec.Limits, spec.hostConf()
	k.NetConfig().DNS = spec.DNS
	c.setPrivileged()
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
	if err := c.setupAudio(); err != nil {
		c.shutdownVM()
		return fmt.Errorf("audio: %w", err)
	}
	if err := c.serveDocker(); err != nil {
		c.shutdownVM()
		return err
	}
	if spec.Network != nil {
		if err := k.JoinNetwork(spec.Network); err != nil {
			c.shutdownVM()
			return err
		}
	}
	if c.screen != nil {
		// Viewers find it from now on; without them (other systems), it is
		// a screen that nobody looks at.
		if err := c.screen.Listen(screen.ServiceName(c.ID)); err != nil && err != screen.ErrUnsupported {
			fmt.Fprintf(os.Stderr, "bacon: screen: %v\n", err)
		}
	}
	c.writeEtc()
	c.writeADBKeys()
	k.NetConfig().Isolated = spec.NoNetwork
	k.NetConfig().HostNetwork = spec.HostNetwork
	if spec.Prepare != nil {
		if err := spec.Prepare(c); err != nil {
			c.shutdownVM()
			return err
		}
	}
	c.setReadOnly(spec.ReadOnlyRoot)
	return nil
}

// setPrivileged lets a privileged container run a Docker daemon of its own.
func (c *Container) setPrivileged() {
	if c.Spec.Privileged {
		c.K.SetPrivileged(c.Spec.HostDial)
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
	if c.screen != nil {
		c.screen.Close()
		c.screen = nil
	}
	if c.M != nil {
		if c.K != nil {
			c.K.CloseAudio()
			c.K.CloseVideo()
			c.K.UnmountAll()
			c.K.NetConfig().CloseNetwork()
			c.K.CloseHost()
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

// Release lets go of the kernel of a stopped container, so that its memory
// goes: what its tmpfs mounts hold (Android's /data), its processes, their
// mount namespaces. The root file system stays; Start boots a new kernel.
// Nothing may use K, Init or TTY of the run any more.
func (c *Container) Release() {
	c.Stop()
	c.K, c.Init, c.TTY = nil, nil, nil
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
// newID, for Restore (forkPaths: on Linux in c's own directories, which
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
		lf, err := store.OpenLayer(diff)
		if err != nil {
			return nil, fmt.Errorf("layer %s: %w", diff, err)
		}
		c.layers = append(c.layers, lf)
		layers[lf.Name()] = lf
	}
	m, err := vm.NewMachine(vm.Config{RAM: cp.RAM(), VCPU: cp.VCPUs(), Shared: pcache.Default(c.store, vm.CacheUnit()), XlateCache: xlateCache(c.store)})
	vm.DropToken() // before any guest code runs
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
	c.K.Conf = spec.hostConf()
	c.K.SetLimits(spec.Limits)
	c.K.NetConfig().DNS = spec.DNS
	c.K.HostPorts, c.K.OnSighting, c.K.OnBurst, c.K.NewTap = spec.HostPorts, spec.OnSighting, spec.OnBurst, spec.NewTap
	c.setPrivileged()
	if spec.Network != nil {
		if err := c.K.JoinNetwork(spec.Network); err != nil {
			return nil, err
		}
		c.writeEtc() // the address is another one
	}
	c.setReadOnly(false)
	if err := c.serveDocker(); err != nil {
		return nil, err
	}
	c.setReadOnly(spec.ReadOnlyRoot)
	r.Start()
	for _, b := range spec.Binds {
		c.rewatch(b)
	}
	return c, nil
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
	binds, tmpfs := mountOrder(c.Spec.Binds), slices.Clone(c.Spec.Tmpfs)
	slices.SortStableFunc(tmpfs, func(a, b Tmpfs) int { return depth(a.Guest) - depth(b.Guest) })
	// New volumes get the files of the image first, before anything is
	// mounted: a bind mount above one (/app over /app/node_modules) would
	// hide them, and the volume would get the host's files instead.
	for i, b := range binds {
		if !b.NeedsCopyUp() {
			continue
		}
		src, err := vfs.NewHostDir(vfs.Resolve(b.Host))
		if err != nil {
			continue // bind reports it
		}
		mp, err := c.MkdirAll(b.Guest)
		if err != nil {
			return fmt.Errorf("bind target %s: %w", b.Guest, err)
		}
		if err := c.copyUp(mp, src); err != nil {
			return fmt.Errorf("files of the image for volume %s: %w", b.Guest, err)
		}
		binds[i].Populate = false
	}
	for len(binds) > 0 || len(tmpfs) > 0 {
		if len(binds) == 0 || len(tmpfs) > 0 && depth(tmpfs[0].Guest) <= depth(binds[0].Guest) {
			if err := c.mountTmpfs(tmpfs[0]); err != nil {
				return err
			}
			tmpfs = tmpfs[1:]
			continue
		}
		if err := c.bind(binds[0]); err != nil {
			return err
		}
		binds = binds[1:]
	}
	return nil
}

// depth is how many directories a mount point is below the root.
func depth(guest string) int { return strings.Count(path.Clean("/"+guest), "/") }

// mountOrder sorts mounts like Docker: a directory comes before what is mounted
// below it, which it would hide otherwise.
func mountOrder(binds []Bind) []Bind {
	out := slices.Clone(binds)
	slices.SortStableFunc(out, func(a, b Bind) int { return depth(a.Guest) - depth(b.Guest) })
	return out
}

func (c *Container) unmountBinds() {
	for _, mp := range c.mountpoints {
		vfs.Unmount(mp)
	}
	c.mountpoints = nil
}

func (c *Container) bind(b Bind) error {
	b.Host = vfs.Resolve(b.Host) // a link to a file, too, mounts the file
	src, err := vfs.NewHostDir(b.Host)
	if err != nil {
		// Single-file binds: mount the parent directory's file node.
		fi, serr := vfs.StatHost(b.Host)
		if serr != nil {
			return fmt.Errorf("bind %s: %w", b.Host, serr)
		}
		if fi.IsDir() {
			return fmt.Errorf("bind %s: %v", b.Host, err)
		}
		return c.bindFile(b)
	}
	if !b.OwnerOnly {
		src.ShareHost()
	}
	mp, err := c.MkdirAll(b.Guest)
	if err != nil {
		return fmt.Errorf("bind target %s: %w", b.Guest, err)
	}
	if b.NeedsCopyUp() {
		if err := c.copyUp(mp, src); err != nil {
			return fmt.Errorf("files of the image for volume %s: %w", b.Guest, err)
		}
	}
	src.FS.ReadOnly = b.ReadOnly
	vfs.Mount(mp, src)
	c.mountpoints = append(c.mountpoints, mp)
	c.watch(src, "")
	return nil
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
	n := parent.HostChild(filepath.Base(b.Host))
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
	onNetwork := c.Spec.Network != nil && !c.Spec.Network.Loopback && !(c.Spec.DirectDNS && len(c.Spec.DNS) > 0)
	resolv := resolvConf(onNetwork, c.Spec.DNS, c.Spec.DNSSearch, c.Spec.DNSOptions, hostos.HostDNS())
	for p, text := range map[string]string{"/etc/hosts": hosts, "/etc/hostname": k.Hostname + "\n", "/etc/resolv.conf": resolv} {
		// A file of the user that is mounted there must not be overwritten.
		if !slices.ContainsFunc(c.Spec.Binds, func(b Bind) bool { return path.Clean(b.Guest) == p }) {
			k.WriteFile(p, []byte(text), 0o644)
		}
	}
}

// resolvConf is /etc/resolv.conf. A container on a network asks the DNS
// server of the network, which forwards to the servers of the container (dns)
// or else of the host, as in Docker. Without a network it asks them itself.
// As in Docker, the search domains are the host's unless the container has
// its own.
func resolvConf(onNetwork bool, dns []netip.Addr, search, opts []string, host hostos.DNS) string {
	text := ""
	switch {
	case onNetwork:
		text = "nameserver " + kernel.DNSAddr.String() + "\n"
	case len(dns) > 0:
		for _, a := range dns {
			text += "nameserver " + a.String() + "\n"
		}
	default:
		// Only servers on port 53 that are not the host's loopback (which
		// would be the container's), as Docker leaves out 127.0.0.53.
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

// env is the environment of a process: the image's, then base, the
// container's (-e) and extra.
func (c *Container) env(base, extra []string, tty bool) []string {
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
	for _, kv := range base {
		set(kv)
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

// groups returns the supplementary groups of a user given as for
// resolveUser: those in /etc/group, unless the user was given with a group,
// and those of the spec.
func (c *Container) groups(u string, gid uint32) ([]uint32, error) {
	user, group, _ := strings.Cut(u, ":")
	if user == "" {
		user = "root"
	}
	if n, err := strconv.ParseUint(user, 10, 32); err == nil {
		c.readEtc("/etc/passwd", func(f []string) {
			if id, err := strconv.ParseUint(f[min(2, len(f)-1)], 10, 32); err == nil && id == n {
				user = f[0]
			}
		})
	}
	byName, out := map[string]uint32{}, []uint32{gid}
	c.readEtc("/etc/group", func(f []string) {
		if len(f) < 4 {
			return
		}
		id, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil {
			return
		}
		byName[f[0]] = uint32(id)
		if group == "" && slices.Contains(strings.Split(f[3], ","), user) && !slices.Contains(out, uint32(id)) {
			out = append(out, uint32(id))
		}
	})
	for _, g := range c.Spec.GroupAdd {
		id, ok := byName[g]
		if n, err := strconv.ParseUint(g, 10, 32); err == nil {
			id, ok = uint32(n), true
		}
		if !ok {
			return nil, fmt.Errorf("unable to find group %s", g)
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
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
		first: true, init: c.Spec.Init, Argv: argv, Env: c.Spec.Env, WorkingDir: wd, User: c.defaultUser(), TTY: c.Spec.TTY,
		Stdin: c.Spec.Stdin, Stdout: c.Spec.Stdout, Stderr: c.Spec.Stderr, Rows: c.Spec.Rows, Cols: c.Spec.Cols,
	})
	if err != nil {
		c.shutdownVM()
		return err
	}
	c.Init, c.TTY = p, tty
	c.startAndroidIME()
	return nil
}

// ExecSpec describes a process to start in a running container.
type ExecSpec struct {
	Argv       []string
	Env        []string
	WorkingDir string
	User       string
	TTY        bool
	Stdin      io.Reader `json:"-"`
	Stdout     io.Writer `json:"-"`
	Stderr     io.Writer `json:"-"`
	Rows, Cols uint16
	Privileged bool // all capabilities, whatever the container has

	init  bool
	first bool // the container's own process, not an exec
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
	var base []string
	if c.Spec.Android && !e.first {
		base = c.androidEnv()
	}
	env := c.env(base, e.Env, e.TTY)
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
	if c.Spec.Android && !e.first && c.androidScript(exe) {
		// As adb shell, whose commands go through sh: a script without #!
		// (monkey, and others of /system/bin) runs in Android's shell,
		// as the shell runs a file that execve calls ENOEXEC.
		argv = append([]string{"/system/bin/sh", exe}, argv[1:]...)
		exe = "/system/bin/sh"
	}
	o := kernel.SpawnOptions{Path: exe, Argv: argv, Envp: env, Cwd: wd, UID: uid, GID: gid,
		Caps: kernel.DefaultCaps, NoNewPrivs: c.Spec.NoNewPrivs}
	if c.Spec.Caps != nil {
		o.Caps = *c.Spec.Caps
	}
	if e.Privileged {
		if o.Caps, err = kernel.ContainerCaps(true, nil, nil); err != nil {
			return nil, nil, err
		}
	}
	if c.Spec.Android && e.first {
		// Android's init without CAP_SYS_BOOT knows that it is in a
		// container (IsRebootCapable): a SIGTERM from outside (bacon stop)
		// shuts Android down ("shutdown,container"), and init exits when
		// done instead of calling reboot. With it, init ignored the
		// signal, and a stop waited for its timeout and killed Android.
		o.Caps = o.Caps.WithoutReboot()
	}
	o.Rlimits, o.Init = c.Spec.Rlimits, e.init
	o.UnderInit = c.Spec.Android && !e.first
	if o.Groups, err = c.groups(e.User, gid); err != nil {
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
