package kernel

// /dev/dri/renderD128: a virtio-gpu render node for Mesa's Venus Vulkan
// driver. There is no virtio device: the DRM ioctls go straight to
// virglrenderer (internal/virgl), which runs the Vulkan command streams on
// the host's Vulkan (MoltenVK on macOS, the GPU's driver elsewhere).
//
// Only what Venus uses is implemented: one context per open file with the
// Venus capset, host blob resources that are mapped into the guest as host
// windows, and sync files from EXECBUFFER (Mesa simulates DRM syncobjs with
// them when the driver has no syncobj support, as here).

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/pt"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/virgl"
	"github.com/shibukawa/bacon/internal/vm"
)

const (
	drmMajor    = 226
	renderMinor = 128

	gpuSysDevice = "/sys/devices/platform/bacon-gpu"
)

var (
	gpuDebug   = os.Getenv("BACON_TRACE_VIRTGPU") != ""
	gpuNextCtx atomic.Uint32
	gpuNextRes atomic.Uint32
)

// gpuMinor is the minor number of the Venus render node: renderD128, or
// renderD129 where the screen has renderD128 (Android). Android's gralloc
// (minigbm) takes the first render node whose driver it knows, and its
// backend for virtio_gpu wants virgl's OpenGL; on vkms it makes dumb
// buffers, which Venus imports and the screen shows. Venus looks at every
// render node for virtio_gpu.
func (k *Kernel) gpuMinor() uint32 {
	if k.Screen != nil {
		return renderMinor + 1
	}
	return renderMinor
}

// venusDriver is where Android's Vulkan loader finds Venus
// (ro.hardware.vulkan=virtio), in images that have it.
const venusDriver = "/vendor/lib64/hw/vulkan.virtio.so"

// gpuBootconfig is Android's bootconfig as the container has it: with the
// GPU, and Venus in the image, Vulkan is Venus on the host's GPU instead of
// what the image names (SwiftShader on the CPU, pastel); ANGLE draws OpenGL
// ES with it. The same image serves containers without the GPU.
func (k *Kernel) gpuBootconfig(b []byte) []byte {
	if !k.GPU {
		return b
	}
	w := vfs.Walker{Root: k.Root}
	if n, err := w.Lookup(k.Root, venusDriver, true); err != nil || !n.IsReg() {
		return b
	}
	return withVulkan(b, "virtio")
}

// withVulkan sets androidboot.hardware.vulkan in a bootconfig.
func withVulkan(b []byte, driver string) []byte {
	return withBootParam(b, "androidboot.hardware.vulkan", driver)
}

// withBootParam sets key in a bootconfig (a line of key=value each), adding
// it if it is not there.
func withBootParam(b []byte, key, value string) []byte {
	key += "="
	lines := strings.Split(string(b), "\n")
	found := false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), key) {
			lines[i], found = key+value, true
		}
	}
	if !found {
		last := lines[len(lines)-1] // "" after the last newline
		lines = append(lines[:len(lines)-1], key+value, last)
	}
	return []byte(strings.Join(lines, "\n"))
}

// setupRenderNode creates the Venus render node (gpuMinor) and the sysfs
// entries libdrm reads to enumerate it as a platform device.
func (k *Kernel) setupRenderNode(dev, sys *vfs.Inode) {
	dir := func(parent *vfs.Inode, name string) *vfs.Inode {
		if c := parent.Child(name); c != nil {
			return c
		}
		d := vfs.NewInode(parent.FS, S_IFDIR|0o555)
		parent.SetChild(name, d)
		return d
	}
	link := func(parent *vfs.Inode, name, target string) {
		n := vfs.NewInode(parent.FS, S_IFLNK|0o777)
		n.Target = target
		parent.SetChild(name, n)
	}
	text := func(parent *vfs.Inode, name, s string) {
		parent.SetChild(name, genText(func() string { return s }))
	}
	minor := k.gpuMinor()
	name := "renderD" + itoa(int(minor))

	dri := dir(dev, "dri")
	dri.Mode = S_IFDIR | 0o755
	n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
	n.Rdev = vfs.Mkdev(drmMajor, minor)
	n.GID = 993 // "render" in Debian's /etc/group; the mode lets anyone in
	dri.SetChild(name, n)

	// /sys/devices/platform/bacon-gpu is the device; its drm/renderD128 is the
	// node, which /sys/dev/char/226:128 and /sys/class/drm/renderD128 point to.
	plat := dir(dir(sys, "devices"), "platform")
	gpu := dir(plat, "bacon-gpu")
	link(gpu, "subsystem", "/sys/bus/platform")
	link(gpu, "driver", "/sys/bus/platform/drivers/virtio_gpu")
	text(gpu, "uevent", "DRIVER=virtio_gpu\nOF_FULLNAME=/bacon-gpu\nOF_COMPATIBLE_0=bacon,virtio-gpu\nOF_COMPATIBLE_N=1\nMODALIAS=platform:bacon-gpu\n")
	node := dir(dir(gpu, "drm"), name)
	link(node, "device", gpuSysDevice)
	link(node, "subsystem", "/sys/class/drm")
	text(node, "dev", itoa(drmMajor)+":"+itoa(int(minor))+"\n")
	text(node, "uevent", "MAJOR="+itoa(drmMajor)+"\nMINOR="+itoa(int(minor))+"\nDEVNAME=dri/"+name+"\nDEVTYPE=drm_minor\n")
	dir(dir(dir(dir(sys, "bus"), "platform"), "drivers"), "virtio_gpu")
	link(dir(dir(sys, "class"), "drm"), name, gpuSysDevice+"/drm/"+name)
	link(dir(dir(sys, "dev"), "char"), itoa(drmMajor)+":"+itoa(int(minor)), gpuSysDevice+"/drm/"+name)
}

// gpuBO is a blob resource. GEM handles and dma-bufs hold references; the
// resource goes when the last one does and the guest has unmapped it.
type gpuBO struct {
	res     uint32
	size    uint64
	blobMem uint32
	mem     *vm.PhysMem

	mu   sync.Mutex
	refs int
	obj  *mm.SharedObject // the guest's view, once mapped
	w    *vm.Window

	// kms is the dumb buffer that an imported resource is (PRIME of a
	// screen's buffer), which it keeps; nil for the render node's own.
	kms *kmsDmabuf
}

func (b *gpuBO) get() {
	b.mu.Lock()
	b.refs++
	b.mu.Unlock()
}

func (b *gpuBO) put() {
	b.mu.Lock()
	b.refs--
	last := b.refs == 0
	obj, w := b.obj, b.w
	b.mu.Unlock()
	if !last {
		return
	}
	if b.kms != nil {
		virgl.Unref(b.res)
		b.kms.Release()
		return
	}
	if obj == nil {
		virgl.Unref(b.res)
		return
	}
	// The window's free function unrefs the resource once the guest's
	// mappings are gone too.
	obj.Release()
	b.mem.PutWindow(w)
}

// object returns the shared object that maps the resource, mapping it into
// bacon and the guest physical address space the first time.
func (b *gpuBO) object(length uint64) (*mm.SharedObject, error) {
	if b.kms != nil { // the screen's memory, mapped already
		if length > b.kms.buf.w.Size {
			return nil, EINVAL
		}
		return b.kms.buf.obj, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.obj == nil {
		host, size, err := virgl.Map(b.res)
		if err != nil {
			return nil, EINVAL
		}
		// The host maps whole host pages (16 KiB on Apple silicon); so does
		// the hypervisor.
		hp := uint64(os.Getpagesize())
		span := (size + hp - 1) &^ (hp - 1)
		res := b.res
		f, off := virgl.File(res)
		w, err := b.mem.AddFileWindow(f, off, host, span, true, func() {
			virgl.Unmap(res)
			virgl.Unref(res)
		})
		if err != nil {
			virgl.Unmap(res)
			fmt.Fprintf(os.Stderr, "bacon: virtgpu: cannot map resource %d (%#x+%#x): %v\n", res, host, size, err)
			return nil, ENOMEM
		}
		watchBlob(b.mem, w, res)
		b.w, b.obj = w, mm.NewHostObject(b.mem, w.PA, span/mm.PageSize)
		// Memory that the GPU writes past the CPU's caches is read past
		// them in the guest too: otherwise, with KVM, the guest reads what
		// its caches still hold (a fence that never signals).
		switch virgl.Cache(res) {
		case virgl.CacheWC:
			b.obj.SetMemType(pt.MemWC)
		case virgl.CacheUncached:
			b.obj.SetMemType(pt.MemUC)
		}
		if f != nil {
			// Without KVM, each piece that a stub maps of a file costs a
			// lot more than a page does.
			b.obj.SetFaultAround(512)
		}
	}
	if length > b.w.Size {
		return nil, EINVAL
	}
	return b.obj, nil
}

// gpuFence is a sync file: readable once the GPU has passed it. The
// ioctls of sync files are in syncfile.go.
type gpuFence struct {
	fileBase
	id       uint64
	signaled atomic.Bool
	q        WaitQueue

	k     *Kernel      // for the time it signaled; nil: none is kept
	kind  fenceKind    // whose it is, for SYNC_IOC_FILE_INFO
	at    atomic.Int64 // CLOCK_MONOTONIC when it signaled, in ns
	parts []*gpuFence  // of a merged fence (SYNC_IOC_MERGE): the fences it waits for
	name  [32]byte     // the sync file's, from SYNC_IOC_MERGE
}

func (f *gpuFence) signal() {
	if f.k != nil && f.at.Load() == 0 {
		f.at.CompareAndSwap(0, int64(f.k.monoNow()))
	}
	f.signaled.Store(true)
	f.q.Notify()
}

func (f *gpuFence) Queue() *WaitQueue { return &f.q }
func (f *gpuFence) Readiness(mask uint32) uint32 {
	if f.signaled.Load() {
		return POLLIN & mask
	}
	return 0
}
func (f *gpuFence) Stat(*File) (Stat, error) { return Stat{Mode: S_IFREG | 0o600}, nil }
func (f *gpuFence) Release()                 {}

// gpuDmabuf is a dma-buf of a resource, for sharing it between contexts.
type gpuDmabuf struct {
	fileBase
	bo *gpuBO
	q  WaitQueue
}

func (d *gpuDmabuf) Queue() *WaitQueue            { return &d.q }
func (d *gpuDmabuf) Readiness(mask uint32) uint32 { return (POLLIN | POLLOUT) & mask }
func (d *gpuDmabuf) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFREG | 0o600, Size: int64(d.bo.size)}, nil
}
func (d *gpuDmabuf) Release() { d.bo.put() }
func (d *gpuDmabuf) Seek(_ *File, off int64, whence int) (int64, error) {
	return dmabufSeek(off, whence, d.bo.size)
}

// dmabufSeek is lseek of a dma-buf as Linux has it: to its start or its
// end, which tells its size (minigbm asks so), and nowhere else.
func dmabufSeek(off int64, whence int, size uint64) (int64, error) {
	switch {
	case off != 0:
		return 0, EINVAL
	case whence == 0:
		return 0, nil
	case whence == 2:
		return int64(size), nil
	}
	return 0, EINVAL
}
func (d *gpuDmabuf) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	obj, err := d.bo.object(off + length)
	return obj, off, err
}

// virtgpuFile is one open of the render node.
type virtgpuFile struct {
	fileBase
	k  *Kernel
	q  WaitQueue
	mu sync.Mutex

	ctx     uint32 // 0 until CONTEXT_INIT
	handles map[uint32]*gpuBO
	next    uint32 // last GEM handle given out

	fenceMu  sync.Mutex
	fenceSeq uint64
	pending  map[uint32][]*gpuFence // by ring, oldest first
}

func (k *Kernel) openRenderNode() (FileOps, error) {
	if err := virgl.Init(); err != nil {
		k.Unsupported("virtgpu: " + err.Error())
		return nil, ENODEV
	}
	return &virtgpuFile{k: k, handles: map[uint32]*gpuBO{}, pending: map[uint32][]*gpuFence{}}, nil
}

func (g *virtgpuFile) Queue() *WaitQueue            { return &g.q }
func (g *virtgpuFile) Readiness(mask uint32) uint32 { return 0 }

func (g *virtgpuFile) Release() {
	g.mu.Lock()
	ctx, hs := g.ctx, g.handles
	g.handles = nil
	g.mu.Unlock()
	for _, b := range hs {
		if ctx != 0 {
			virgl.Detach(ctx, b.res)
		}
		b.put()
	}
	if ctx != 0 {
		virgl.DestroyContext(ctx)
	}
	// Nothing signals these any more; do not leave waiters hanging.
	g.fenceMu.Lock()
	for _, l := range g.pending {
		for _, f := range l {
			f.signal()
		}
	}
	g.pending = nil
	g.fenceMu.Unlock()
}

// fenceDone signals the fences of a ring up to id (they signal in order).
func (g *virtgpuFile) fenceDone(ring uint32, id uint64) {
	if gpuDebug {
		fmt.Fprintf(os.Stderr, "virtgpu: ctx %d: ring %d passed fence %d\n", g.ctx, ring, id)
	}
	g.fenceMu.Lock()
	l := g.pending[ring]
	i := 0
	for ; i < len(l) && l[i].id <= id; i++ {
		l[i].signal()
	}
	if g.pending != nil {
		g.pending[ring] = l[i:]
	}
	g.fenceMu.Unlock()
}

// mapOffset is the mmap offset of a resource: unique in the container, so
// that it does not depend on the handle.
func mapOffset(res uint32) uint64 { return uint64(res) << 32 }

func (g *virtgpuFile) Mmap(off, length uint64) (*mm.SharedObject, uint64, error) {
	g.mu.Lock()
	var bo *gpuBO
	for _, b := range g.handles {
		if mapOffset(b.res) == off {
			bo = b
			break
		}
	}
	g.mu.Unlock()
	if bo == nil {
		return nil, 0, EINVAL
	}
	obj, err := bo.object(length)
	return obj, 0, err
}

// addHandle gives bo a GEM handle, taking over the caller's reference.
func (g *virtgpuFile) addHandle(bo *gpuBO) uint32 {
	g.mu.Lock()
	defer g.mu.Unlock()
	for h, b := range g.handles {
		if b == bo {
			bo.mu.Lock()
			bo.refs--
			bo.mu.Unlock()
			return h
		}
	}
	g.next++
	g.handles[g.next] = bo
	return g.next
}

func (g *virtgpuFile) handle(h uint32) *gpuBO {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.handles[h]
}

func (g *virtgpuFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd>>8&0xff != 'd' {
		return 0, ENOTTY
	}
	nr, size := uint32(cmd&0xff), int(cmd>>16&0x3fff)
	if size > 256 {
		return 0, EINVAL
	}
	b := make([]byte, size)
	if err := t.P.MM.CopyIn(arg, b); err != nil {
		return 0, EFAULT
	}
	err := g.ioctl(t, nr, b)
	if gpuDebug {
		fmt.Fprintf(os.Stderr, "virtgpu ioctl %#x size %d: %v\n", nr, size, err)
	}
	if err != nil {
		return 0, err
	}
	if cmd>>30&2 != 0 { // _IOC_READ: the structure goes back
		if err := t.P.MM.CopyOut(arg, b); err != nil {
			return 0, EFAULT
		}
	}
	return 0, nil
}

func (g *virtgpuFile) ioctl(t *Thread, nr uint32, b []byte) error {
	le := binary.LittleEndian
	need := func(n int) error {
		if len(b) < n {
			return EINVAL
		}
		return nil
	}
	switch nr {
	case 0x00: // DRM_IOCTL_VERSION
		if err := need(64); err != nil {
			return err
		}
		le.PutUint32(b[0:], 0) // 0.1.0, as Linux's virtio_gpu
		le.PutUint32(b[4:], 1)
		le.PutUint32(b[8:], 0)
		for i, s := range []string{"virtio_gpu", "0", "virtio GPU"} {
			lenOff, ptrOff := 16+16*i, 24+16*i
			if n := le.Uint64(b[lenOff:]); n > 0 && le.Uint64(b[ptrOff:]) != 0 {
				c := []byte(s)
				if uint64(len(c)) > n {
					c = c[:n]
				}
				if err := t.P.MM.CopyOut(le.Uint64(b[ptrOff:]), c); err != nil {
					return EFAULT
				}
			}
			le.PutUint64(b[lenOff:], uint64(len(s)))
		}
		return nil

	case 0x0c: // DRM_IOCTL_GET_CAP
		if err := need(16); err != nil {
			return err
		}
		var v uint64
		switch le.Uint64(b) {
		case 0x5: // DRM_CAP_PRIME
			v = 3 // import and export
		case 0x13, 0x14: // DRM_CAP_SYNCOBJ, DRM_CAP_SYNCOBJ_TIMELINE
			v = 0
		default:
			return EINVAL
		}
		le.PutUint64(b[8:], v)
		return nil

	case 0x09: // DRM_IOCTL_GEM_CLOSE
		if err := need(8); err != nil {
			return err
		}
		h := le.Uint32(b)
		g.mu.Lock()
		bo := g.handles[h]
		delete(g.handles, h)
		ctx := g.ctx
		g.mu.Unlock()
		if bo == nil {
			return EINVAL
		}
		if ctx != 0 {
			virgl.Detach(ctx, bo.res)
		}
		bo.put()
		return nil

	case 0x2d: // DRM_IOCTL_PRIME_HANDLE_TO_FD
		if err := need(12); err != nil {
			return err
		}
		bo := g.handle(le.Uint32(b))
		if bo == nil {
			return ENOENT
		}
		flags := le.Uint32(b[4:])
		bo.get()
		file := NewFile(&gpuDmabuf{bo: bo}, nil, O_RDWR, "/dmabuf:")
		fd, err := t.FDs().Install(file, 0, flags&O_CLOEXEC != 0, t.P.fdLimit())
		if err != nil {
			return err
		}
		le.PutUint32(b[8:], uint32(fd))
		return nil

	case 0x2e: // DRM_IOCTL_PRIME_FD_TO_HANDLE
		if err := need(12); err != nil {
			return err
		}
		file, err := t.FDs().Get(int(int32(le.Uint32(b[8:]))))
		if err != nil {
			return err
		}
		defer file.DecRef()
		var bo *gpuBO
		switch d := file.Ops.(type) {
		case *gpuDmabuf:
			d.bo.get()
			bo = d.bo
		case *kmsDmabuf: // a buffer of the screen, which gralloc made
			if bo, err = importScreenBuffer(t, d); err != nil {
				return err
			}
		default:
			return EINVAL
		}
		h := g.addHandle(bo)
		g.mu.Lock()
		ctx := g.ctx
		g.mu.Unlock()
		if ctx != 0 {
			virgl.Attach(ctx, bo.res)
		}
		le.PutUint32(b[0:], h)
		return nil
	}

	switch nr - 0x40 { // virtio-gpu
	case 0x01: // MAP
		if err := need(16); err != nil {
			return err
		}
		bo := g.handle(le.Uint32(b[8:]))
		if bo == nil {
			return ENOENT
		}
		le.PutUint64(b, mapOffset(bo.res))
		return nil

	case 0x02: // EXECBUFFER
		return g.execbuffer(t, b)

	case 0x03: // GETPARAM
		if err := need(16); err != nil {
			return err
		}
		var v uint32
		switch le.Uint64(b) {
		case 1, 2, 3, 4, 6: // 3D_FEATURES, CAPSET_QUERY_FIX, RESOURCE_BLOB, HOST_VISIBLE, CONTEXT_INIT
			v = 1
		case 5, 8: // CROSS_DEVICE, EXPLICIT_DEBUG_NAME
			v = 0
		case 7: // SUPPORTED_CAPSET_IDs
			v = 1 << virgl.CapsetVenus
		case 9: // BLOB_ALIGNMENT (newer Mesa; read only with HOST_VISIBLE)
			v = uint32(os.Getpagesize())
		default:
			return EINVAL
		}
		var out [4]byte
		le.PutUint32(out[:], v)
		if err := t.P.MM.CopyOut(le.Uint64(b[8:]), out[:]); err != nil {
			return EFAULT
		}
		return nil

	case 0x05: // RESOURCE_INFO
		if err := need(16); err != nil {
			return err
		}
		bo := g.handle(le.Uint32(b))
		if bo == nil {
			return ENOENT
		}
		le.PutUint32(b[4:], bo.res)
		le.PutUint32(b[8:], uint32(bo.size))
		le.PutUint32(b[12:], bo.blobMem)
		return nil

	case 0x08: // WAIT: blob resources have no implicit fences
		if err := need(8); err != nil {
			return err
		}
		if g.handle(le.Uint32(b)) == nil {
			return ENOENT
		}
		return nil

	case 0x09: // GET_CAPS
		if err := need(24); err != nil {
			return err
		}
		caps := virgl.Capset(le.Uint32(b))
		if caps == nil || le.Uint32(b[4:]) != 0 {
			return EINVAL
		}
		if n := int(le.Uint32(b[16:])); n < len(caps) {
			caps = caps[:n]
		}
		if err := t.P.MM.CopyOut(le.Uint64(b[8:]), caps); err != nil {
			return EFAULT
		}
		return nil

	case 0x0a: // RESOURCE_CREATE_BLOB
		return g.createBlob(t, b)

	case 0x0b: // CONTEXT_INIT
		return g.contextInit(t, b)
	}
	t.P.k.Unsupported(fmt.Sprintf("virtgpu ioctl %#x size %d", nr, len(b)))
	return EINVAL
}

func (g *virtgpuFile) contextInit(t *Thread, b []byte) error {
	le := binary.LittleEndian
	if len(b) < 16 {
		return EINVAL
	}
	n := le.Uint32(b)
	if n > 16 {
		return EINVAL
	}
	params := make([]byte, 16*n)
	if err := t.P.MM.CopyIn(le.Uint64(b[8:]), params); err != nil {
		return EFAULT
	}
	capset := uint32(0)
	for i := uint32(0); i < n; i++ {
		p, v := le.Uint64(params[16*i:]), le.Uint64(params[16*i+8:])
		switch p {
		case 1: // CAPSET_ID
			capset = uint32(v)
		case 2: // NUM_RINGS: fences on any ring index are accepted
		case 3: // POLL_RINGS_MASK
			if v != 0 {
				return EINVAL // no DRM events
			}
		case 4: // DEBUG_NAME
		default:
			return EINVAL
		}
	}
	if capset != virgl.CapsetVenus {
		return EINVAL
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx != 0 {
		return EEXIST
	}
	id := gpuNextCtx.Add(1)
	if err := virgl.CreateContext(id, capset, "bacon", g.fenceDone); err != nil {
		fmt.Fprintf(os.Stderr, "bacon: virtgpu: %v\n", err)
		return ENOMEM
	}
	g.ctx = id
	return nil
}

func (g *virtgpuFile) context() (uint32, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx == 0 {
		return 0, EINVAL
	}
	return g.ctx, nil
}

// importScreenBuffer makes a resource of a dumb buffer, which Venus imports
// (a window's buffer from gralloc, which it draws into): its memory, a
// POSIX shared memory object (screen.NewGPUBuffer on macOS), goes to the
// render server, which imports it into Vulkan as host memory; on Windows it
// is the GPU's memory, whose handle virglrenderer imports.
func importScreenBuffer(t *Thread, d *kmsDmabuf) (*gpuBO, error) {
	sb := d.buf.sb
	handle, memType, size, uuid, gpu := sb.GPU()
	if sb.File == nil && !gpu {
		return nil, EINVAL // memory of bacon's own, which the GPU cannot reach
	}
	res := gpuNextRes.Add(1)
	var err error
	if gpu {
		err = virgl.ImportGPUMemory(res, handle, memType, size, uuid)
	} else {
		err = virgl.ImportShm(res, sb.File, d.buf.size)
	}
	if err != nil {
		if gpuDebug {
			fmt.Fprintf(os.Stderr, "virtgpu: %v\n", err)
		}
		return nil, EINVAL
	}
	d.d.mu.Lock()
	d.buf.refs++ // the resource's, given back with it
	d.d.mu.Unlock()
	keep := &kmsDmabuf{d: d.d, buf: d.buf}
	return &gpuBO{res: res, size: d.buf.size, blobMem: virgl.BlobMemHost3D, mem: t.P.k.M.Mem, refs: 1, kms: keep}, nil
}

func (g *virtgpuFile) createBlob(t *Thread, b []byte) error {
	le := binary.LittleEndian
	if len(b) < 48 { // 56 with blob_hints (Linux 6.13+), which are only hints
		return EINVAL
	}
	ctx, err := g.context()
	if err != nil {
		return err
	}
	mem, flags, size := le.Uint32(b[0:]), le.Uint32(b[4:]), le.Uint64(b[16:])
	cmdSize, cmd, blobID := le.Uint32(b[28:]), le.Uint64(b[32:]), le.Uint64(b[40:])
	if mem != virgl.BlobMemHost3D || size == 0 || cmdSize%4 != 0 || cmdSize > 1<<20 {
		return EINVAL
	}
	if cmdSize > 0 {
		c := make([]byte, cmdSize)
		if err := t.P.MM.CopyIn(cmd, c); err != nil {
			return EFAULT
		}
		if err := virgl.Submit(ctx, c); err != nil {
			return EINVAL
		}
	}
	res := gpuNextRes.Add(1)
	if err := virgl.CreateBlob(res, ctx, mem, flags, blobID, size); err != nil {
		if gpuDebug {
			fmt.Fprintf(os.Stderr, "virtgpu: %v\n", err)
		}
		return EINVAL
	}
	bo := &gpuBO{res: res, size: size, blobMem: mem, mem: t.P.k.M.Mem, refs: 1}
	h := g.addHandle(bo)
	le.PutUint32(b[8:], h)
	le.PutUint32(b[12:], res)
	return nil
}

func (g *virtgpuFile) execbuffer(t *Thread, b []byte) error {
	const (
		fenceIn  = 1
		fenceOut = 2
		ringIdx  = 4
	)
	le := binary.LittleEndian
	if len(b) < 64 {
		return EINVAL
	}
	ctx, err := g.context()
	if err != nil {
		return err
	}
	flags, size, cmd := le.Uint32(b[0:]), le.Uint32(b[4:]), le.Uint64(b[8:])
	ring := uint32(0)
	if flags&ringIdx != 0 {
		ring = le.Uint32(b[32:])
	}
	if flags&^(fenceIn|fenceOut|ringIdx) != 0 || size%4 != 0 || size > 64<<20 ||
		le.Uint32(b[40:]) != 0 || le.Uint32(b[44:]) != 0 { // no syncobjs
		return EINVAL
	}
	if flags&fenceIn != 0 {
		if err := waitFence(t, int(int32(le.Uint32(b[28:])))); err != nil {
			return err
		}
	}
	if size > 0 {
		c := make([]byte, size)
		if err := t.P.MM.CopyIn(cmd, c); err != nil {
			return EFAULT
		}
		if err := virgl.Submit(ctx, c); err != nil {
			return EINVAL
		}
	}
	if flags&fenceOut == 0 {
		if gpuDebug {
			fmt.Fprintf(os.Stderr, "virtgpu: ctx %d: submit %d bytes on ring %d (flags %#x), no fence\n", ctx, size, ring, flags)
		}
		return nil
	}
	g.fenceMu.Lock()
	g.fenceSeq++
	fence := &gpuFence{id: g.fenceSeq, k: g.k, kind: fenceGPU}
	g.pending[ring] = append(g.pending[ring], fence)
	g.fenceMu.Unlock()
	if gpuDebug {
		fmt.Fprintf(os.Stderr, "virtgpu: ctx %d: submit %d bytes on ring %d (flags %#x), fence %d\n", ctx, size, ring, flags, fence.id)
	}
	if err := virgl.CreateFence(ctx, ring, fence.id); err != nil {
		if gpuDebug {
			fmt.Fprintf(os.Stderr, "virtgpu: ctx %d: fence %d: %v\n", ctx, fence.id, err)
		}
		fence.signal() // the work was submitted; do not block forever
	}
	fd, err := t.FDs().Install(NewFile(fence, nil, O_RDWR, "anon_inode:sync_file"), 0, true, t.P.fdLimit())
	if err != nil {
		return err
	}
	le.PutUint32(b[28:], uint32(fd))
	return nil
}

// waitFence blocks until a sync file from EXECBUFFER signals.
func waitFence(t *Thread, fd int) error {
	file, err := t.FDs().Get(fd)
	if err != nil {
		return err
	}
	defer file.DecRef()
	f, ok := file.Ops.(*gpuFence)
	if !ok {
		return EINVAL
	}
	ch := make(chan struct{}, 1)
	f.q.Subscribe(ch)
	defer f.q.Unsubscribe(ch)
	for !f.signaled.Load() {
		<-ch
	}
	return nil
}
