package kernel

// /dev/dxg: the GPU paravirtualisation interface of WSL2. Linux GPU libraries
// shipped with Windows drivers (libcuda.so, libdxcore.so, ...) talk to it
// with ioctls that mirror the D3DKMT* functions of gdi32.dll. WSL2 forwards
// them over VMBus; bacon calls the functions directly, translating pointers.
//
// The structures have the same layout on both sides. Memory the driver shares
// with the caller (fences, locked allocations) appears at a host address and
// is mapped into the guest through a vm.Window.
//
// Prototype: all guest processes share bacon's D3DKMT process, hence one GPU
// virtual address space.

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/virgl"
	"github.com/shibukawa/bacon/internal/vm"
)

const dxgMinor = 258

// GPUSupported reports whether this host can give containers its GPUs
// (Kernel.GPU).
const GPUSupported = true

// dxgSupported: the GPU is offered as /dev/dxg. With virglrenderer beside
// bacon there is also a DRM render node, for Vulkan (virtgpu.go).
const dxgSupported = true

// InitGPU prepares the host side of Kernel.GPU. virglrenderer is loaded when
// a program opens the render node: those for /dev/dxg do without it.
func InitGPU() error { return nil }

func (k *Kernel) setupGPU(dev, sys *vfs.Inode) {
	n := vfs.NewInode(dev.FS, S_IFCHR|0o666)
	n.Rdev = vfs.Mkdev(10, dxgMinor)
	dev.SetChild("dxg", n)
	if _, err := virgl.Locate(); err == nil && k.M.Mem.HasWindows() {
		k.setupRenderNode(dev, sys)
	}
}

var gdi32 = syscall.NewLazyDLL("gdi32.dll")

// dxgPtr describes a pointer in an ioctl structure to count*elem bytes.
type dxgPtr struct {
	off   int // offset of the pointer
	count int // offset of the uint32 element count
	elem  int
	out   bool // copy back after the call
	min   int  // elements when the count is 0 (one for a whole resource)
}

type dxgOp struct {
	name string // D3DKMT function without the prefix
	size int    // structure size
	ptrs []dxgPtr
	// after runs on success with the structure as the host returned it and
	// may rewrite it before it is copied to the guest.
	after func(c *dxgCall) error
	// before runs ahead of the call, for objects that are going away.
	before func(c *dxgCall) error
}

type dxgCall struct {
	t  *Thread
	d  *dxgFile
	b  []byte // the structure
	in []byte // its original contents
}

func (c *dxgCall) u32(off int) uint32       { return binary.LittleEndian.Uint32(c.b[off:]) }
func (c *dxgCall) u64(off int) uint64       { return binary.LittleEndian.Uint64(c.b[off:]) }
func (c *dxgCall) setU64(off int, v uint64) { binary.LittleEndian.PutUint64(c.b[off:], v) }

const dxgMaxBuf = 16 << 20

var dxgOps map[uint32]*dxgOp

func init() {
	handles := func(off, count int) dxgPtr { return dxgPtr{off: off, count: count, elem: 4} }
	values := func(off, count int) dxgPtr { return dxgPtr{off: off, count: count, elem: 8} }
	dxgOps = map[uint32]*dxgOp{
		0x01: {name: "OpenAdapterFromLuid", size: 12, after: func(c *dxgCall) error { c.d.track(dxgAdapter, c.u32(8)); return nil }},
		0x02: {name: "CreateDevice", size: 64, after: func(c *dxgCall) error { c.d.track(dxgDevice, c.u32(12)); return nil }},
		0x04: {name: "CreateContextVirtual", size: 40, ptrs: []dxgPtr{{off: 16, count: 24, elem: 1, out: true}}},
		0x05: {name: "DestroyContext", size: 4},
		0x07: {name: "CreatePagingQueue", size: 32, after: func(c *dxgCall) error { return c.mapFence(16, c.u32(8)) }},
		0x08: {name: "ReserveGpuVirtualAddress", size: 72, after: func(c *dxgCall) error {
			c.d.mu.Lock()
			c.d.reserved[c.u64(56)] = dxgRange{c.u32(0), c.u64(32)}
			c.d.mu.Unlock()
			return nil
		}},
		0x09: {name: "QueryAdapterInfo", size: 24, ptrs: []dxgPtr{{off: 8, count: 16, elem: 1, out: true}}},
		0x0a: {name: "QueryVideoMemoryInfo", size: 56},
		0x0b: {name: "MakeResident", size: 48, ptrs: []dxgPtr{handles(8, 4), handles(16, 4)}},
		0x0c: {name: "MapGpuVirtualAddress", size: 104},
		0x0d: {name: "Escape", size: 32, ptrs: []dxgPtr{{off: 16, count: 24, elem: 1, out: true}}},
		0x0e: {name: "GetDeviceState", size: 56},
		0x0f: {name: "SubmitCommand", size: 384, ptrs: []dxgPtr{{off: 288, count: 296, elem: 1}, handles(376, 368)}},
		0x10: {name: "CreateSynchronizationObject2", size: 96, after: func(c *dxgCall) error {
			if c.u32(8) != 5 && c.u32(8) != 6 { // only monitored fences have a CPU address
				return nil
			}
			off := 24
			if c.u32(8) == 6 {
				off = 32
			}
			return c.mapFence(off, c.u32(88))
		}},
		0x11: {name: "SignalSynchronizationObject2", size: 464},
		0x12: {name: "WaitForSynchronizationObject2", size: 200},
		0x15: {name: "CloseAdapter", size: 4, before: func(c *dxgCall) error { c.d.untrack(c.u32(0)); return nil }},
		0x16: {name: "ChangeVideoMemoryReservation", size: 32},
		0x18: {name: "CreateHwQueue", size: 48, ptrs: []dxgPtr{{off: 16, count: 8, elem: 1, out: true}}, after: func(c *dxgCall) error { return c.mapFence(32, c.u32(24)) }},
		0x19: {name: "DestroyDevice", size: 4, before: func(c *dxgCall) error { c.d.untrack(c.u32(0)); return nil }},
		0x1b: {name: "DestroyHwQueue", size: 4, before: func(c *dxgCall) error { c.unmapFence(c.u32(0)); return nil }},
		0x1c: {name: "DestroyPagingQueue", size: 4, before: func(c *dxgCall) error { c.unmapFence(c.u32(0)); return nil }},
		0x1d: {name: "DestroySynchronizationObject", size: 4, before: func(c *dxgCall) error { c.unmapFence(c.u32(0)); return nil }},
		0x1e: {name: "Evict", size: 32, ptrs: []dxgPtr{handles(8, 4)}},
		0x20: {name: "FreeGpuVirtualAddress", size: 24, after: func(c *dxgCall) error {
			c.d.mu.Lock()
			delete(c.d.reserved, c.u64(8))
			c.d.mu.Unlock()
			return nil
		}},
		0x1f: {name: "FlushHeapTransitions", size: 4},
		0x21: {name: "GetContextInProcessSchedulingPriority", size: 8},
		0x22: {name: "GetContextSchedulingPriority", size: 8},
		0x24: {name: "InvalidateCache", size: 24},
		0x27: {name: "OfferAllocations", size: 40, ptrs: []dxgPtr{handles(8, 24), handles(16, 24)}},
		0x2a: {name: "QueryAllocationResidency", size: 32, ptrs: []dxgPtr{handles(8, 16), {off: 24, count: 16, elem: 4, out: true, min: 1}}},
		0x2c: {name: "ReclaimAllocations2", size: 40, ptrs: []dxgPtr{handles(8, 4), handles(16, 4), {off: 24, count: 4, elem: 4, out: true}}},
		0x2e: {name: "SetAllocationPriority", size: 32, ptrs: []dxgPtr{handles(8, 16), {off: 24, count: 16, elem: 4, min: 1}}},
		0x2f: {name: "SetContextInProcessSchedulingPriority", size: 8},
		0x30: {name: "SetContextSchedulingPriority", size: 8},
		0x39: {name: "UpdateGpuVirtualAddress", size: 56, ptrs: []dxgPtr{{off: 16, count: 12, elem: 64}}},
		0x3c: {name: "GetAllocationPriority", size: 32, ptrs: []dxgPtr{handles(8, 16), {off: 24, count: 16, elem: 4, out: true, min: 1}}},
		0x3d: {name: "QueryClockCalibration", size: 40},
		0x43: {name: "QueryStatistics", size: 0x328},
		0x26: {name: "MarkDeviceAsError", size: 8},
		0x31: {name: "SignalSynchronizationObjectFromCpu", size: 32, ptrs: []dxgPtr{handles(8, 4), values(16, 4)}},
		0x32: {name: "SignalSynchronizationObjectFromGpu", size: 80, ptrs: []dxgPtr{handles(8, 4), values(16, 4)}},
		0x34: {name: "SubmitCommandToHwQueue", size: 56, ptrs: []dxgPtr{{off: 32, count: 28, elem: 1}, handles(48, 40)}},
		0x35: {name: "SubmitSignalSyncObjectsToHwQueue", size: 40, ptrs: []dxgPtr{handles(8, 4), handles(24, 16), values(32, 16)}},
		0x36: {name: "SubmitWaitForSyncObjectsToHwQueue", size: 24, ptrs: []dxgPtr{handles(8, 4), values(16, 4)}},
		0x38: {name: "UpdateAllocationProperty", size: 40},
		0x3b: {name: "WaitForSynchronizationObjectFromGpu", size: 80, ptrs: []dxgPtr{handles(8, 4), values(16, 4)}},
	}
}

type dxgKind int

const (
	dxgAdapter dxgKind = iota
	dxgDevice
)

type dxgRange struct {
	adapter uint32
	size    uint64
}

type dxgFence struct {
	w  *vm.Window
	as *mm.AddressSpace
	va uint64 // guest page
}

// dxgFile is one open of /dev/dxg. It owns what was created through it.
type dxgFile struct {
	fileBase
	mu       sync.Mutex
	mem      *vm.PhysMem
	objs     map[uint32]dxgKind
	fences   map[uint32]dxgFence
	allocs   map[uint32][]*vm.Window // by allocation or resource handle
	reserved map[uint64]dxgRange
}

func newDxgFile() *dxgFile {
	return &dxgFile{objs: map[uint32]dxgKind{}, fences: map[uint32]dxgFence{},
		allocs: map[uint32][]*vm.Window{}, reserved: map[uint64]dxgRange{}}
}

func (d *dxgFile) track(k dxgKind, h uint32) {
	d.mu.Lock()
	d.objs[h] = k
	d.mu.Unlock()
}

func (d *dxgFile) untrack(h uint32) {
	d.mu.Lock()
	delete(d.objs, h)
	d.mu.Unlock()
}

// callKMT calls a D3DKMT function and returns its NTSTATUS.
func callKMT(name string, b []byte) (int32, error) {
	p := gdi32.NewProc("D3DKMT" + name)
	if err := p.Find(); err != nil {
		return 0, EINVAL
	}
	r, _, _ := p.Call(uintptr(unsafe.Pointer(&b[0])))
	return int32(r), nil
}

// Release destroys everything the guest left behind.
func (d *dxgFile) Release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, f := range d.fences {
		d.mem.RevokeWindow(f.w)
		d.mem.PutWindow(f.w)
	}
	destroy := func(kind dxgKind, name string) {
		for h, k := range d.objs {
			if k == kind {
				b := make([]byte, 8)
				binary.LittleEndian.PutUint32(b, h)
				callKMT(name, b)
			}
		}
	}
	destroy(dxgDevice, "DestroyDevice")
	for va, r := range d.reserved {
		b := make([]byte, 24)
		binary.LittleEndian.PutUint32(b, r.adapter)
		binary.LittleEndian.PutUint64(b[8:], va)
		binary.LittleEndian.PutUint64(b[16:], r.size)
		callKMT("FreeGpuVirtualAddress", b)
	}
	destroy(dxgAdapter, "CloseAdapter")
	for _, ws := range d.allocs {
		for _, w := range ws {
			d.mem.PutWindow(w)
		}
	}
	d.fences, d.objs, d.allocs, d.reserved = nil, nil, nil, nil
}

var dxgDebug = os.Getenv("BACON_TRACE_DXG") != ""

func (d *dxgFile) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd>>8&0xff != 0x47 {
		return 0, ENOTTY
	}
	d.mu.Lock()
	d.mem = t.P.k.M.Mem
	d.mu.Unlock()
	nr, size := uint32(cmd&0xff), int(cmd>>16&0x3fff)
	if size == 0 || size > 4096 {
		return 0, EINVAL
	}
	c := &dxgCall{t: t, d: d, b: make([]byte, (size+7)&^7), in: make([]byte, size)}
	if err := t.P.MM.CopyIn(arg, c.b[:size]); err != nil {
		return 0, EFAULT
	}
	copy(c.in, c.b)
	var st int32
	var err error
	name := ""
	switch op := dxgOps[nr]; {
	case op != nil && op.size == size:
		name = op.name
		st, err = c.run(op)
	case nr == 0x06 && size == 72:
		name = "CreateAllocation2"
		st, err = c.createAllocation()
	case nr == 0x14 && size == 16:
		name = "EnumAdapters2"
		st, err = c.enumAdapters(name, 0, 8)
	case nr == 0x3e && size == 24:
		name = "EnumAdapters3"
		st, err = c.enumAdapters(name, 8, 16)
	case nr == 0x33 && size == 96:
		name = "SignalSynchronizationObjectFromGpu2"
		st, err = c.signalFromGPU2()
	case nr == 0x3f && size == 40:
		name = "ShareObjects"
		st, err = c.shareObjects()
	case nr == 0x40 && size == 88:
		name = "OpenSyncObjectFromNtHandle2"
		st, err = c.openSync()
	case nr == 0x41 && size == 40:
		name = "QueryResourceInfoFromNtHandle"
		st, err = c.queryShared()
	case nr == 0x42 && size == 104:
		name = "OpenResourceFromNtHandle"
		st, err = c.openShared()
	case nr == 0x13 && size == 24:
		name = "DestroyAllocation2"
		st, err = c.destroyAllocation()
	case nr == 0x25 && size == 24:
		name = "Lock2"
		st, err = c.lock()
	case nr == 0x37 && size == 8:
		name = "Unlock2"
		c.unmapFence(c.u32(4))
		st, err = callKMT(name, c.b)
	case nr == 0x3a && size == 40:
		name = "WaitForSynchronizationObjectFromCpu"
		st, err = c.waitFromCPU()
	default:
		t.P.k.Unsupported(fmt.Sprintf("dxg ioctl %#x size %d", nr, size))
		return 0, EINVAL
	}
	if dxgDebug {
		fmt.Fprintf(os.Stderr, "dxg %#x %s = %#x %v\n  in  %s\n  out %s\n", nr, name, uint32(st), err, dxgHex(c.in), dxgHex(c.b[:size]))
	}
	if err != nil {
		return 0, err
	}
	// Failures update the structure too (for example required sizes).
	if err := t.P.MM.CopyOut(arg, c.b[:size]); err != nil {
		return 0, EFAULT
	}
	return dxgStatus(st)
}

func dxgHex(b []byte) string {
	s := ""
	for i := 0; i+4 <= len(b) && i < 256; i += 4 {
		s += fmt.Sprintf("%x ", binary.LittleEndian.Uint32(b[i:]))
	}
	return s
}

// dxgStatus converts an NTSTATUS the way the WSL2 driver does; libdxcore
// depends on it. Success codes such as STATUS_PENDING are returned as is.
func dxgStatus(st int32) (uint64, error) {
	if st >= 0 {
		return uint64(st), nil
	}
	switch uint32(st) {
	case 0xC0000035:
		return 0, EEXIST
	case 0xC0000017:
		return 0, ENOMEM
	case 0xC0000033, 0xC0000034:
		return 0, ENOENT
	case 0xC0000023:
		return 0, EOVERFLOW
	case 0xC00002B6:
		return 0, ENODEV
	case 0xC0000022:
		return 0, EACCES
	case 0xC00000BB, 0xC0000002:
		return 0, EPERM
	case 0xC000001D:
		return 0, EOPNOTSUPP
	case 0xC0000008:
		return 0, EBADF
	case 0xC01E0102:
		return 0, EINPROGRESS
	case 0xC0000024:
		return 0, EPROTOTYPE
	}
	return 0, EINVAL
}

// copyIn replaces the guest pointer at off in b by a host copy of n bytes.
func (c *dxgCall) copyIn(b []byte, off, n int) ([]byte, error) {
	va := binary.LittleEndian.Uint64(b[off:])
	if va == 0 {
		return nil, nil
	}
	if n < 0 || n > dxgMaxBuf {
		return nil, EINVAL
	}
	h := make([]byte, n+8) // never empty
	if err := c.t.P.MM.CopyIn(va, h[:n]); err != nil {
		return nil, EFAULT
	}
	binary.LittleEndian.PutUint64(b[off:], uint64(uintptr(unsafe.Pointer(&h[0]))))
	return h[:n], nil
}

func (c *dxgCall) run(op *dxgOp) (int32, error) {
	bufs := make([][]byte, len(op.ptrs))
	for i, p := range op.ptrs {
		n := max(uint64(binary.LittleEndian.Uint32(c.in[p.count:])), uint64(p.min)) * uint64(p.elem)
		h, err := c.copyIn(c.b, p.off, int(min(n, dxgMaxBuf+1)))
		if err != nil {
			return 0, err
		}
		bufs[i] = h
	}
	if op.before != nil {
		if err := op.before(c); err != nil {
			return 0, err
		}
	}
	st, err := callKMT(op.name, c.b)
	runtime.KeepAlive(bufs)
	if err != nil {
		return 0, err
	}
	if op.name == "QueryAdapterInfo" && st >= 0 {
		dxgFixAdapterType(c.u32(4), bufs[0])
	}
	for i, p := range op.ptrs {
		va := binary.LittleEndian.Uint64(c.in[p.off:])
		c.setU64(p.off, va)
		if p.out && bufs[i] != nil {
			if err := c.t.P.MM.CopyOut(va, bufs[i]); err != nil {
				return 0, EFAULT
			}
		}
	}
	if st >= 0 && op.after != nil {
		if err := op.after(c); err != nil {
			return 0, err
		}
	}
	return st, nil
}

// dxgFixAdapterType reports the adapter as the WSL2 driver does.
func dxgFixAdapterType(typ uint32, b []byte) {
	if typ != 15 && typ != 57 || len(b) < 4 {
		return
	}
	v := binary.LittleEndian.Uint32(b)
	v |= 1 << 7                                    // paravirtualized
	v &^= 1<<1 | 1<<3 | 1<<6 | 1<<8 | 1<<9 | 1<<11 // display, post, indirect, acg, vidpn, compute only
	binary.LittleEndian.PutUint32(b, v)
}

// enumAdapters implements EnumAdapters2 and 3: count and ptr are the offsets
// of the element count and the adapter array. Like WSL2 it lists only real
// GPUs, not software renderers or virtual displays.
func (c *dxgCall) enumAdapters(name string, count, ptr int) (int32, error) {
	const infoSize, max = 20, 64
	guest, room := c.u64(ptr), c.u32(count)
	list := make([]byte, infoSize*max)
	c.setU64(ptr, uint64(uintptr(unsafe.Pointer(&list[0]))))
	binary.LittleEndian.PutUint32(c.b[count:], max)
	st, err := callKMT(name, c.b)
	runtime.KeepAlive(list)
	c.setU64(ptr, guest)
	if err != nil || st < 0 {
		return st, err
	}
	var gpus []byte
	closeAll := func(b []byte) {
		for ; len(b) > 0; b = b[infoSize:] {
			callKMT("CloseAdapter", append([]byte(nil), b[:8]...))
		}
	}
	for i := 0; i < int(min(c.u32(count), max)); i++ {
		a := list[i*infoSize : (i+1)*infoSize]
		if dxgRealGPU(binary.LittleEndian.Uint32(a)) {
			gpus = append(gpus, a...)
		} else {
			closeAll(a)
		}
	}
	n := uint32(len(gpus) / infoSize)
	binary.LittleEndian.PutUint32(c.b[count:], n)
	if guest == 0 { // only the count is wanted
		closeAll(gpus)
		return 0, nil
	}
	if room < n {
		closeAll(gpus)
		const STATUS_BUFFER_TOO_SMALL = -0x3fffffdd
		return STATUS_BUFFER_TOO_SMALL, nil
	}
	for i := 0; i < len(gpus); i += infoSize {
		c.d.track(dxgAdapter, binary.LittleEndian.Uint32(gpus[i:]))
	}
	if err := c.t.P.MM.CopyOut(guest, gpus); err != nil {
		return 0, EFAULT
	}
	return 0, nil
}

// dxgRealGPU reports whether the adapter is a hardware renderer.
func dxgRealGPU(adapter uint32) bool {
	const typeQuery, render, software, indirect = 15, 1 << 0, 1 << 2, 1 << 6
	v := make([]byte, 8)
	q := make([]byte, 24)
	binary.LittleEndian.PutUint32(q, adapter)
	binary.LittleEndian.PutUint32(q[4:], typeQuery)
	binary.LittleEndian.PutUint64(q[8:], uint64(uintptr(unsafe.Pointer(&v[0]))))
	binary.LittleEndian.PutUint32(q[16:], 4)
	st, err := callKMT("QueryAdapterInfo", q)
	runtime.KeepAlive(v)
	return err == nil && st >= 0 && binary.LittleEndian.Uint32(v)&(render|software|indirect) == render
}

// mapFence maps the host page holding the fence value whose address is at off
// into the guest and replaces the address.
func (c *dxgCall) mapFence(off int, handle uint32) error {
	host := uintptr(c.u64(off))
	if host == 0 {
		return nil
	}
	va, err := c.mapHost(host&^4095, 4096, handle, false)
	if err != nil {
		return err
	}
	c.setU64(off, va+uint64(host&4095))
	return nil
}

func (c *dxgCall) mapHost(host uintptr, size uint64, handle uint32, writable bool) (uint64, error) {
	mem, as := c.t.P.k.M.Mem, c.t.P.MM
	w, err := mem.AddWindow(host, size, writable, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bacon: dxg: cannot map host memory %#x+%#x: %v\n", host, size, err)
		return 0, ENOMEM
	}
	prot := mm.PROT_READ
	if writable {
		prot |= mm.PROT_WRITE
	}
	obj := mm.NewHostObject(mem, w.PA, size/4096)
	va, err := as.Mmap(0, size, prot, mm.MAP_SHARED, nil, 0, obj, "/dev/dxg")
	obj.Release() // the mapping keeps it
	if err != nil {
		mem.PutWindow(w)
		return 0, ENOMEM
	}
	c.d.mu.Lock()
	c.d.fences[handle] = dxgFence{w, as, va}
	c.d.mu.Unlock()
	return va, nil
}

func (c *dxgCall) unmapFence(handle uint32) {
	c.d.mu.Lock()
	f, ok := c.d.fences[handle]
	delete(c.d.fences, handle)
	c.d.mu.Unlock()
	if !ok {
		return
	}
	f.as.Munmap(f.va, f.w.Size)
	mem := c.t.P.k.M.Mem
	mem.RevokeWindow(f.w)
	mem.PutWindow(f.w)
}

// createAllocation copies the nested allocation descriptors. An allocation
// may use the caller's memory (pSystemMem); the driver needs that memory
// contiguous in bacon's address space, see hostMemory.
func (c *dxgCall) createAllocation() (int32, error) {
	const infoSize = 96
	flags, count := c.u32(56), int(c.u32(44))
	if flags&(1<<17) != 0 || count == 0 || count > 1024 { // existing section
		return 0, EINVAL
	}
	runtimeData, err := c.copyIn(c.b, 16, int(c.u32(24)))
	if err != nil {
		return 0, err
	}
	n := int(c.u32(40))
	if flags&(1<<16) != 0 { // standard allocation descriptor
		n = 24
	}
	priv, err := c.copyIn(c.b, 32, n)
	if err != nil {
		return 0, err
	}
	infoVA := c.u64(48)
	infos, err := c.copyIn(c.b, 48, count*infoSize)
	if err != nil || infos == nil {
		return 0, EFAULT
	}
	type saved struct {
		sysmem, privVA uint64
		priv           []byte
		w              *vm.Window
	}
	mem := c.t.P.k.M.Mem
	sv := make([]saved, count)
	drop := func() {
		for _, s := range sv {
			if s.w != nil {
				mem.PutWindow(s.w)
			}
		}
	}
	for i := range sv {
		b, s := infos[i*infoSize:], &sv[i]
		s.sysmem, s.privVA = binary.LittleEndian.Uint64(b[8:]), binary.LittleEndian.Uint64(b[16:])
		if s.priv, err = c.copyIn(b, 16, int(binary.LittleEndian.Uint32(b[24:]))); err != nil {
			drop()
			return 0, err
		}
		if s.sysmem != 0 {
			h, w, err := c.hostMemory(s.sysmem)
			if err != nil {
				drop()
				return 0, err
			}
			s.w = w
			binary.LittleEndian.PutUint64(b[8:], uint64(h))
		}
	}
	st, err := callKMT("CreateAllocation2", c.b)
	runtime.KeepAlive(runtimeData)
	runtime.KeepAlive(priv)
	if err != nil || st < 0 {
		drop()
	}
	if err != nil {
		return 0, err
	}
	for i, s := range sv {
		b := infos[i*infoSize:]
		binary.LittleEndian.PutUint64(b[8:], s.sysmem)
		binary.LittleEndian.PutUint64(b[16:], s.privVA)
		if s.priv != nil {
			if err := c.t.P.MM.CopyOut(s.privVA, s.priv); err != nil {
				return 0, EFAULT
			}
		}
		if s.w != nil && st >= 0 {
			// Destroying either the resource or the allocation ends the use.
			key := c.u32(4)
			if key == 0 {
				key = binary.LittleEndian.Uint32(b)
			}
			c.d.mu.Lock()
			c.d.allocs[key] = append(c.d.allocs[key], s.w)
			c.d.mu.Unlock()
		}
	}
	if err := c.t.P.MM.CopyOut(infoVA, infos); err != nil {
		return 0, EFAULT
	}
	for _, off := range []int{16, 32, 48} {
		c.setU64(off, binary.LittleEndian.Uint64(c.in[off:]))
	}
	return st, nil
}

// hostMemory returns the host address of guest memory at va, first moving the
// mapping into contiguous host memory if necessary. The size the driver will
// use is only known to it, so everything up to the end of the mapping moves.
// The returned window is held for the caller.
func (c *dxgCall) hostMemory(va uint64) (uintptr, *vm.Window, error) {
	mem, as := c.t.P.k.M.Mem, c.t.P.MM
	if va&4095 != 0 {
		return 0, nil, EINVAL
	}
	v, ok := as.FindVMA(va)
	if !ok {
		return 0, nil, EFAULT
	}
	if w := mem.WindowAt(as.PhysAddr(va)); w != nil {
		mem.HoldWindow(w)
		return w.Host + uintptr(as.PhysAddr(va)-w.PA), w, nil
	}
	size := v.End - va
	h, err := vm.AllocHost(size)
	if err != nil {
		return 0, nil, ENOMEM
	}
	w, err := mem.AddWindow(h, size, true, func() { vm.FreeHost(h) })
	if err != nil {
		vm.FreeHost(h)
		return 0, nil, ENOMEM
	}
	obj := mm.NewHostObject(mem, w.PA, size/4096)
	err = as.ReplaceWithShared(va, size, obj)
	obj.Release() // the mapping keeps it
	if err != nil {
		mem.PutWindow(w)
		return 0, nil, EFAULT
	}
	if dxgDebug {
		fmt.Fprintf(os.Stderr, "dxg sysmem %#x+%#x (%s) -> host %#x\n", va, size, v.Name, h)
	}
	return h, w, nil
}

func (c *dxgCall) destroyAllocation() (int32, error) {
	n := int(c.u32(16))
	if n > 10240 {
		return 0, EINVAL
	}
	hs, err := c.copyIn(c.b, 8, n*4)
	if err != nil {
		return 0, err
	}
	keys := []uint32{c.u32(4)}
	if hs != nil {
		for i := 0; i < n; i++ {
			keys = append(keys, binary.LittleEndian.Uint32(hs[i*4:]))
		}
	}
	for _, h := range keys {
		c.unmapFence(h) // a leftover Lock2 mapping
	}
	st, err := callKMT("DestroyAllocation2", c.b)
	runtime.KeepAlive(hs)
	c.setU64(8, binary.LittleEndian.Uint64(c.in[8:]))
	if err != nil || st < 0 {
		return st, err
	}
	for _, h := range keys {
		c.d.mu.Lock()
		ws := c.d.allocs[h]
		delete(c.d.allocs, h)
		c.d.mu.Unlock()
		for _, w := range ws {
			c.t.P.k.M.Mem.PutWindow(w)
		}
	}
	return st, nil
}

// lock maps an allocation's memory into the guest.
func (c *dxgCall) lock() (int32, error) {
	st, err := callKMT("Lock2", c.b)
	if err != nil || st < 0 {
		return st, err
	}
	host := uintptr(c.u64(16))
	size := vm.HostRegion(host)
	if size == 0 || host&4095 != 0 {
		return 0, ENOMEM
	}
	va, err := c.mapHost(host, size, c.u32(4), true)
	if err != nil {
		return 0, err
	}
	c.setU64(16, va)
	return st, nil
}

// waitFromCPU waits for fences. With an event (an eventfd in the guest) the
// call returns at once and the event is signalled later.
func (c *dxgCall) waitFromCPU() (int32, error) {
	n := int(c.u32(4))
	if n > 1024 {
		return 0, EINVAL
	}
	objs, err := c.copyIn(c.b, 8, n*4)
	if err != nil {
		return 0, err
	}
	vals, err := c.copyIn(c.b, 16, n*8)
	if err != nil {
		return 0, err
	}
	var ev *File
	if fd := c.u64(24); fd != 0 {
		if ev, err = c.t.P.FDs.Get(int(fd)); err != nil {
			return 0, err
		}
	}
	h, err := newHostEvent()
	if err != nil {
		if ev != nil {
			ev.DecRef()
		}
		return 0, ENOMEM
	}
	c.setU64(24, uint64(h))
	st, err := callKMT("WaitForSynchronizationObjectFromCpu", c.b)
	runtime.KeepAlive(objs)
	runtime.KeepAlive(vals)
	copy(c.b, c.in)
	if err != nil || st < 0 {
		syscall.CloseHandle(h)
		if ev != nil {
			ev.DecRef()
		}
		return st, err
	}
	done := c.forwardEvent(h, ev)
	if ev != nil {
		return st, nil
	}
	for {
		if err := c.t.Block(done, -1); err != nil {
			return 0, err
		}
		select {
		case <-done:
			return 0, nil
		default:
		}
	}
}

// forwardEvent waits for the host event h, then closes it and signals the
// guest eventfd ev (if any), dropping the reference to it.
func (c *dxgCall) forwardEvent(h syscall.Handle, ev *File) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		syscall.WaitForSingleObject(h, syscall.INFINITE)
		syscall.CloseHandle(h)
		close(done)
		if ev != nil {
			ev.Ops.Write(c.t, ev, []byte{1, 0, 0, 0, 0, 0, 0, 0})
			ev.DecRef()
		}
	}()
	return done
}

// signalFromGPU2 signals fences, or a guest eventfd when the enqueue_cpu_event
// flag is set, once the GPU gets there.
func (c *dxgCall) signalFromGPU2() (int32, error) {
	const enqueueCPUEvent = 1 << 1
	n, ctxs := int(c.u32(0)), int(c.u32(20))
	if n > 1024 || ctxs > 64 {
		return 0, EINVAL
	}
	objs, err := c.copyIn(c.b, 8, n*4)
	if err != nil {
		return 0, err
	}
	ctx, err := c.copyIn(c.b, 24, ctxs*4)
	if err != nil {
		return 0, err
	}
	var vals []byte
	var h syscall.Handle
	var ev *File
	if c.u32(16)&enqueueCPUEvent != 0 {
		if ev, err = c.t.P.FDs.Get(int(c.u64(32))); err != nil {
			return 0, err
		}
		if h, err = newHostEvent(); err != nil {
			ev.DecRef()
			return 0, ENOMEM
		}
		c.setU64(32, uint64(h))
	} else if vals, err = c.copyIn(c.b, 32, n*8); err != nil {
		return 0, err
	}
	st, err := callKMT("SignalSynchronizationObjectFromGpu2", c.b)
	runtime.KeepAlive(objs)
	runtime.KeepAlive(ctx)
	runtime.KeepAlive(vals)
	copy(c.b, c.in)
	if ev != nil {
		if err != nil || st < 0 {
			syscall.CloseHandle(h)
			ev.DecRef()
		} else {
			c.forwardEvent(h, ev)
		}
	}
	return st, err
}

// dxgShared is the file descriptor form of an NT handle to a shared fence or
// resource, so that it can be passed to other guest processes.
type dxgShared struct {
	fileBase
	h syscall.Handle
}

func (s *dxgShared) Release() { syscall.CloseHandle(s.h) }

// shared replaces the descriptor at off by its NT handle until done runs.
func (c *dxgCall) shared(off int) (done func(), err error) {
	f, err := c.t.P.FDs.Get(int(c.u64(off)))
	if err != nil {
		return nil, err
	}
	s, ok := f.Ops.(*dxgShared)
	if !ok {
		f.DecRef()
		return nil, EINVAL
	}
	c.setU64(off, uint64(s.h))
	return func() {
		c.setU64(off, binary.LittleEndian.Uint64(c.in[off:]))
		f.DecRef()
	}, nil
}

func (c *dxgCall) shareObjects() (int32, error) {
	if c.u32(0) != 1 {
		return 0, EINVAL
	}
	objs, err := c.copyIn(c.b, 8, 4)
	if err != nil || objs == nil {
		return 0, EFAULT
	}
	p := gdi32.NewProc("D3DKMTShareObjects")
	if p.Find() != nil {
		return 0, EINVAL
	}
	var attr [6]uint64 // OBJECT_ATTRIBUTES: Length first
	attr[0] = 48
	var h syscall.Handle
	const genericAll = 0x10000000
	r, _, _ := p.Call(1, uintptr(unsafe.Pointer(&objs[0])), uintptr(unsafe.Pointer(&attr)), genericAll, uintptr(unsafe.Pointer(&h)))
	c.setU64(8, binary.LittleEndian.Uint64(c.in[8:]))
	if int32(r) < 0 {
		return int32(r), nil
	}
	f := NewFile(&dxgShared{h: h}, nil, O_RDWR, "anon_inode:[dxg]")
	fd, err := c.t.P.FDs.Install(f, 0, true, c.t.P.fdLimit())
	if err != nil {
		f.DecRef()
		return 0, err
	}
	var out [8]byte
	binary.LittleEndian.PutUint64(out[:], uint64(fd))
	if err := c.t.P.MM.CopyOut(c.u64(32), out[:]); err != nil {
		c.t.P.FDs.Close(fd)
		return 0, EFAULT
	}
	return int32(r), nil
}

func (c *dxgCall) openSync() (int32, error) {
	done, err := c.shared(0)
	if err != nil {
		return 0, err
	}
	st, err := callKMT("OpenSyncObjectFromNtHandle2", c.b)
	done()
	if err != nil || st < 0 {
		return st, err
	}
	return st, c.mapFence(24, c.u32(16))
}

func (c *dxgCall) queryShared() (int32, error) {
	done, err := c.shared(8)
	if err != nil {
		return 0, err
	}
	defer done()
	return c.run(&dxgOp{name: "QueryResourceInfoFromNtHandle", ptrs: []dxgPtr{{off: 16, count: 24, elem: 1, out: true}}})
}

// openShared opens a shared resource. The driver returns the private data of
// all allocations in one buffer that the allocation list points into.
func (c *dxgCall) openShared() (int32, error) {
	const infoSize = 80
	count := int(c.u32(16))
	if count == 0 || count > 1024 {
		return 0, EINVAL
	}
	done, err := c.shared(8)
	if err != nil {
		return 0, err
	}
	defer done()
	type buf struct {
		off int
		va  uint64
		h   []byte
	}
	bufs := []buf{{off: 24}, {off: 40}, {off: 56}, {off: 72}, {off: 88}}
	sizes := []int{count * infoSize, int(c.u32(32)), int(c.u32(48)), int(c.u32(64)), int(c.u32(96))}
	for i := range bufs {
		b := &bufs[i]
		b.va = c.u64(b.off)
		if b.h, err = c.copyIn(c.b, b.off, sizes[i]); err != nil {
			return 0, err
		}
	}
	infos, total := bufs[0].h, bufs[3]
	if infos == nil {
		return 0, EINVAL
	}
	hostTotal := c.u64(total.off)
	st, err := callKMT("OpenResourceFromNtHandle", c.b)
	runtime.KeepAlive(bufs)
	for _, b := range bufs {
		c.setU64(b.off, b.va)
	}
	if err != nil || st < 0 {
		return st, err
	}
	for i := 0; i < count; i++ {
		p := infos[i*infoSize+8:]
		if v := binary.LittleEndian.Uint64(p); v >= hostTotal && v < hostTotal+uint64(len(total.h))+8 {
			binary.LittleEndian.PutUint64(p, v-hostTotal+total.va)
		}
	}
	for _, b := range bufs {
		if b.h != nil {
			if err := c.t.P.MM.CopyOut(b.va, b.h); err != nil {
				return 0, EFAULT
			}
		}
	}
	return st, nil
}

var procCreateEvent = syscall.NewLazyDLL("kernel32.dll").NewProc("CreateEventW")

func newHostEvent() (syscall.Handle, error) {
	r, _, err := procCreateEvent.Call(0, 0, 0, 0)
	if r == 0 {
		return 0, err
	}
	return syscall.Handle(r), nil
}
