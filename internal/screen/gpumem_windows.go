package screen

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// With the GPU (Venus), the buffers of the screen are Vulkan memory of the
// host's GPU that bacon maps (Host, which the guest sees) and exports as an
// NT handle (VK_EXTERNAL_MEMORY_HANDLE_TYPE_OPAQUE_WIN32_BIT): virglrenderer,
// in this process, imports it where the guest imports gralloc's dma-buf, so
// that Android draws into the buffers themselves, and each viewer imports it
// as the buffer it copies frames from. A section would do for the guest and
// the viewers, but not for the GPU: this one has no VK_EXT_external_memory_host.

const handleOpaqueWin32 = 0x2 // VK_EXTERNAL_MEMORY_HANDLE_TYPE_OPAQUE_WIN32_BIT

const (
	stPhysicalDeviceProperties2 = 1000059001
	stPhysicalDeviceIDProps     = 1000071004
	stExternalMemoryImage       = 1000072001
	stExportMemoryAllocate      = 1000072002
	stImportMemoryWin32Handle   = 1000073000
	stMemoryGetWin32Handle      = 1000073003
)

type vkPhysicalDeviceIDProperties struct {
	sType      uint32
	pNext      unsafe.Pointer
	deviceUUID [16]byte
	driverUUID [16]byte
	luid       [8]byte
	nodeMask   uint32
	luidValid  uint32
}

type vkPhysicalDeviceProperties2 struct {
	sType uint32
	pNext unsafe.Pointer
	props [824]byte // VkPhysicalDeviceProperties
}

type vkExternalMemoryImageCreateInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	handleTypes uint32
}

type vkExportMemoryAllocateInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	handleTypes uint32
}

type vkImportMemoryWin32HandleInfo struct {
	sType      uint32
	pNext      unsafe.Pointer
	handleType uint32
	handle     uintptr
	name       *uint16
}

type vkMemoryGetWin32HandleInfo struct {
	sType      uint32
	pNext      unsafe.Pointer
	memory     uintptr
	handleType uint32
}

// deviceUUID is the UUID of a physical device (Vulkan 1.1).
func deviceUUID(phys uintptr) [16]byte {
	id := &vkPhysicalDeviceIDProperties{sType: stPhysicalDeviceIDProps}
	p := &vkPhysicalDeviceProperties2{sType: stPhysicalDeviceProperties2, pNext: unsafe.Pointer(id)}
	vk("vkGetPhysicalDeviceProperties2", phys, uintptr(unsafe.Pointer(p)))
	return id.deviceUUID
}

// deviceExtension reports whether a physical device has an extension.
func deviceExtension(phys uintptr, name string) bool {
	var n uint32
	vk("vkEnumerateDeviceExtensionProperties", phys, 0, uintptr(unsafe.Pointer(&n)), 0)
	if n == 0 {
		return false
	}
	exts := make([]vkExtensionProperties, n)
	vk("vkEnumerateDeviceExtensionProperties", phys, 0, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&exts[0])))
	for _, e := range exts[:n] {
		if s, _, _ := bytes.Cut(e.name[:], []byte{0}); string(s) == name {
			return true
		}
	}
	return false
}

// gpuAllocator makes the buffers' memory: a Vulkan device of its own on the
// GPU that Venus uses.
type gpuAllocator struct {
	inst, phys, dev uintptr
	uuid            [16]byte
	memType         uint32
	getHandle       uintptr // vkGetMemoryWin32HandleKHR
	name            string
}

// gpuMemory is a buffer's Vulkan memory.
type gpuMemory struct {
	mem    uintptr // VkDeviceMemory
	handle windows.Handle
	size   uint64
}

var gpuAlloc = sync.OnceValues(newGPUAllocator)

// newGPUAllocator takes the GPU that ANGLE takes in the guest (Venus lists
// the host's devices in their order): the first discrete one, else the first
// integrated one, else the first.
func newGPUAllocator() (*gpuAllocator, error) {
	if err := loadVulkan(); err != nil {
		return nil, err
	}
	a := &gpuAllocator{}
	app := &vkApplicationInfo{sType: stApplicationInfo, appName: cstr("bacon"), engineName: cstr("bacon"), apiVersion: 1<<22 | 1<<12}
	ici := &vkInstanceCreateInfo{sType: stInstanceCreateInfo, appInfo: app}
	if err := vkErr("vkCreateInstance", vk("vkCreateInstance", uintptr(unsafe.Pointer(ici)), 0, uintptr(unsafe.Pointer(&a.inst)))); err != nil {
		return nil, err
	}
	var n uint32
	vk("vkEnumeratePhysicalDevices", a.inst, uintptr(unsafe.Pointer(&n)), 0)
	if n == 0 {
		a.destroy()
		return nil, errors.New("screen: no Vulkan device")
	}
	devs := make([]uintptr, n)
	vk("vkEnumeratePhysicalDevices", a.inst, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&devs[0])))
	best := 0
	for _, d := range devs[:n] {
		props := make([]byte, 1024)
		vk("vkGetPhysicalDeviceProperties", d, uintptr(unsafe.Pointer(&props[0])))
		score := 1
		switch le.Uint32(props[16:]) {
		case 2: // discrete
			score = 3
		case 1: // integrated
			score = 2
		}
		if score > best {
			best, a.phys = score, d
			name, _, _ := bytes.Cut(props[20:20+256], []byte{0})
			a.name = string(name)
		}
	}
	if !deviceExtension(a.phys, "VK_KHR_external_memory_win32") {
		a.destroy()
		return nil, fmt.Errorf("screen: %s has no VK_KHR_external_memory_win32", a.name)
	}
	a.uuid = deviceUUID(a.phys)
	exts, ne := cstrs([]string{"VK_KHR_external_memory_win32"})
	prio := new(float32)
	*prio = 1
	q := &vkDeviceQueueCreateInfo{sType: stDeviceQueueCreateInfo, family: 0, count: 1, priorities: prio}
	dci := &vkDeviceCreateInfo{sType: stDeviceCreateInfo, queueInfoCount: 1, queueInfos: q, extensionCount: ne, extensions: exts}
	if err := vkErr("vkCreateDevice", vk("vkCreateDevice", a.phys, uintptr(unsafe.Pointer(dci)), 0, uintptr(unsafe.Pointer(&a.dev)))); err != nil {
		a.dev = 0
		a.destroy()
		return nil, err
	}
	name := cstr("vkGetMemoryWin32HandleKHR")
	a.getHandle, _, _ = syscall.SyscallN(vkFn["vkGetDeviceProcAddr"], a.dev, uintptr(unsafe.Pointer(name)))
	if a.getHandle == 0 {
		a.destroy()
		return nil, errors.New("screen: no vkGetMemoryWin32HandleKHR")
	}
	t, err := a.pickMemoryType()
	if err != nil {
		a.destroy()
		return nil, err
	}
	a.memType = t
	if os.Getenv("BACON_DEBUG_GPU") != "" {
		fmt.Fprintf(os.Stderr, "screen: buffers in memory type %d of %s\n", t, a.name)
	}
	return a, nil
}

// pickMemoryType is the memory type that the CPU maps coherently and that both
// linear images (Venus's) and buffers (the viewers') of exported memory may
// have, of the GPU's own memory if it can be.
func (a *gpuAllocator) pickMemoryType() (uint32, error) {
	bits := ^uint32(0)
	ext := &vkExternalMemoryImageCreateInfo{sType: stExternalMemoryImage, handleTypes: handleOpaqueWin32}
	ici := &vkImageCreateInfo{sType: stImageCreateInfo, pNext: unsafe.Pointer(ext), imageType: 1, format: fmtR8G8B8A8Unorm,
		extent: [3]uint32{64, 64, 1}, mips: 1, layers: 1, samples: 1, tiling: 1 /* linear */, usage: 0x1 | 0x2 | 0x4 | 0x10}
	var img uintptr
	if vk("vkCreateImage", a.dev, uintptr(unsafe.Pointer(ici)), 0, uintptr(unsafe.Pointer(&img))) == vkSuccess {
		var req vkMemoryRequirements
		vk("vkGetImageMemoryRequirements", a.dev, img, uintptr(unsafe.Pointer(&req)))
		vk("vkDestroyImage", a.dev, img, 0)
		bits &= req.typeBits
	}
	bext := &vkExternalMemoryBufferCreateInfo{sType: stExternalMemoryBuffer, handleTypes: handleOpaqueWin32}
	bci := &vkBufferCreateInfo{sType: stBufferCreateInfo, pNext: unsafe.Pointer(bext), size: 1 << 16, usage: usageTransferSrc}
	var buf uintptr
	if vk("vkCreateBuffer", a.dev, uintptr(unsafe.Pointer(bci)), 0, uintptr(unsafe.Pointer(&buf))) == vkSuccess {
		var req vkMemoryRequirements
		vk("vkGetBufferMemoryRequirements", a.dev, buf, uintptr(unsafe.Pointer(&req)))
		vk("vkDestroyBuffer", a.dev, buf, 0)
		bits &= req.typeBits
	}
	var mp vkMemoryProperties
	vk("vkGetPhysicalDeviceMemoryProperties", a.phys, uintptr(unsafe.Pointer(&mp)))
	const visible, coherent, local = 0x2, 0x4, 0x1
	for _, want := range []uint32{visible | coherent | local, visible | coherent} {
		for i := uint32(0); i < mp.typeCount; i++ {
			if bits&(1<<i) != 0 && mp.types[i].flags&want == want {
				return i, nil
			}
		}
	}
	return 0, fmt.Errorf("screen: %s has no memory for shared buffers that the CPU maps", a.name)
}

func (a *gpuAllocator) destroy() {
	if a.dev != 0 {
		vk("vkDestroyDevice", a.dev, 0)
	}
	if a.inst != 0 {
		vk("vkDestroyInstance", a.inst, 0)
	}
}

// NewGPUBuffer makes a buffer that the host's GPU draws into for the guest
// (Venus): Vulkan memory, mapped. Rows of linear images there are aligned to
// GPUPitchAlign bytes.
func NewGPUBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	a, err := gpuAlloc()
	if err != nil {
		return nil, err
	}
	hp := uint64(os.Getpagesize())
	size = (size + hp - 1) &^ (hp - 1)
	exp := &vkExportMemoryAllocateInfo{sType: stExportMemoryAllocate, handleTypes: handleOpaqueWin32}
	ai := &vkMemoryAllocateInfo{sType: stMemoryAllocateInfo, pNext: unsafe.Pointer(exp), size: size, typeIndex: a.memType}
	g := &gpuMemory{size: size}
	if err := vkErr("vkAllocateMemory", vk("vkAllocateMemory", a.dev, uintptr(unsafe.Pointer(ai)), 0, uintptr(unsafe.Pointer(&g.mem)))); err != nil {
		return nil, err
	}
	var host uintptr
	if err := vkErr("vkMapMemory", vk("vkMapMemory", a.dev, g.mem, 0, uintptr(size), 0, uintptr(unsafe.Pointer(&host)))); err != nil {
		vk("vkFreeMemory", a.dev, g.mem, 0)
		return nil, err
	}
	gi := &vkMemoryGetWin32HandleInfo{sType: stMemoryGetWin32Handle, memory: g.mem, handleType: handleOpaqueWin32}
	if err := vkErr("vkGetMemoryWin32HandleKHR", vkCall(a.getHandle, a.dev, uintptr(unsafe.Pointer(gi)), uintptr(unsafe.Pointer(&g.handle)))); err != nil {
		vk("vkFreeMemory", a.dev, g.mem, 0)
		return nil, err
	}
	return &Buffer{Host: host, Size: size, Width: width, Height: height, Pitch: pitch, id: bufferID(), gpu: g}, nil
}

// GPUPitchAlign is the alignment of the rows of the GPU's linear images, which
// the buffers that it draws into must have (Adreno: 64 bytes).
const GPUPitchAlign = 64

func (g *gpuMemory) free() {
	if a, err := gpuAlloc(); err == nil {
		vk("vkFreeMemory", a.dev, g.mem, 0) // unmaps
	}
	windows.CloseHandle(g.handle)
}

// GPU tells the memory of a buffer of NewGPUBuffer: its NT handle (this
// process's, which stays the buffer's), memory type, size and the UUID of
// its GPU. ok is false for other buffers.
func (b *Buffer) GPU() (handle uintptr, memType uint32, size uint64, uuid [16]byte, ok bool) {
	if b.gpu == nil {
		return 0, 0, 0, uuid, false
	}
	a, err := gpuAlloc()
	if err != nil {
		return 0, 0, 0, uuid, false
	}
	return uintptr(b.gpu.handle), a.memType, b.gpu.size, a.uuid, true
}

// gpuInfo is the data of msgBuffer for a buffer of the GPU, after id,
// width, height and pitch: 1, the memory type, the size and the GPU's UUID.
func gpuInfo(b *Buffer) []byte {
	_, t, size, uuid, ok := b.GPU()
	if !ok {
		return nil
	}
	d := le.AppendUint32(nil, 1)
	d = le.AppendUint32(d, t)
	d = le.AppendUint64(d, size)
	return append(d, uuid[:]...)
}

// parseGPUInfo reads gpuInfo.
func parseGPUInfo(d []byte, handle windows.Handle) *GPUMemory {
	if len(d) < 32 || le.Uint32(d) != 1 {
		return nil
	}
	g := &GPUMemory{Handle: uintptr(handle), MemoryType: le.Uint32(d[4:]), Size: le.Uint64(d[8:])}
	copy(g.DeviceUUID[:], d[16:32])
	return g
}

// addGPUSource makes a buffer of the GPU known to the viewer's GPU: its
// memory imported (the same GPU: the screen's process and this one share
// it), as a buffer that frames are copied from.
func (r *renderer) addGPUSource(id uint32, g *GPUMemory) error {
	s := &frameSource{size: g.Size}
	r.sources[id] = s
	if !r.win32Memory {
		return errors.New("screen: the viewer's GPU cannot import the screen's memory")
	}
	if g.DeviceUUID != r.uuid {
		return errors.New("screen: the screen's buffers are of another GPU than the viewer's")
	}
	ext := &vkExternalMemoryBufferCreateInfo{sType: stExternalMemoryBuffer, handleTypes: handleOpaqueWin32}
	bci := &vkBufferCreateInfo{sType: stBufferCreateInfo, pNext: unsafe.Pointer(ext), size: g.Size, usage: usageTransferSrc}
	if err := vkErr("vkCreateBuffer", vk("vkCreateBuffer", r.dev, uintptr(unsafe.Pointer(bci)), 0, uintptr(unsafe.Pointer(&s.buf)))); err != nil {
		s.buf = 0
		return err
	}
	var req vkMemoryRequirements
	vk("vkGetBufferMemoryRequirements", r.dev, s.buf, uintptr(unsafe.Pointer(&req)))
	if req.typeBits&(1<<g.MemoryType) == 0 || req.size > g.Size {
		r.freeSource(s)
		return fmt.Errorf("screen: a buffer cannot have the screen's memory (type %d)", g.MemoryType)
	}
	imp := &vkImportMemoryWin32HandleInfo{sType: stImportMemoryWin32Handle, handleType: handleOpaqueWin32, handle: g.Handle}
	ai := &vkMemoryAllocateInfo{sType: stMemoryAllocateInfo, pNext: unsafe.Pointer(imp), size: g.Size, typeIndex: g.MemoryType}
	if err := vkErr("vkAllocateMemory (import)", vk("vkAllocateMemory", r.dev, uintptr(unsafe.Pointer(ai)), 0, uintptr(unsafe.Pointer(&s.mem)))); err != nil {
		r.freeSource(s)
		return err
	}
	if err := vkErr("vkBindBufferMemory", vk("vkBindBufferMemory", r.dev, s.buf, s.mem, 0)); err != nil {
		r.freeSource(s)
		return err
	}
	return nil
}

// NewBufferOf is for Linux, where a screen's buffer may be a dma-buf of the
// GPU (virgl.NewScanout, which Windows has not).
func NewBufferOf(f *os.File, width, height, pitch uint32, size uint64) (*Buffer, error) {
	return nil, errors.New("screen: buffers of a file are for Linux")
}
