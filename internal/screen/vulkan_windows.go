package screen

import (
	_ "embed"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Windows viewer draws with Vulkan, through vulkan-1.dll without cgo.
// Each frame is copied by the GPU from the buffer's view (imported as host
// memory, VK_EXT_external_memory_host; else through a staging buffer) into
// a texture of the frame's size, which a quad samples into the swapchain's
// image: the image view puts R and B in their place and makes it opaque,
// and the corners of the quad turn the screen with the device. Each frame
// waits for the GPU, so that it is on its way to the display when the
// viewer says that it is shown.
//
// The shaders are shaders/screen.{vert,frag}, compiled by glslang:
//
//	glslang -V --target-env vulkan1.0 -o screen.vert.spv screen.vert

//go:embed shaders/screen.vert.spv
var vertSPV []byte

//go:embed shaders/screen.frag.spv
var fragSPV []byte

// Vulkan's values that the viewer uses.
const (
	vkSuccess         = 0
	vkSuboptimal      = 1000001003
	vkErrorOutOfDate  = -1000001004
	vkWholeSize       = ^uint64(0)
	vkQueueFamilyNone = ^uint32(0)

	stApplicationInfo         = 0
	stInstanceCreateInfo      = 1
	stDeviceQueueCreateInfo   = 2
	stDeviceCreateInfo        = 3
	stSubmitInfo              = 4
	stMemoryAllocateInfo      = 5
	stFenceCreateInfo         = 8
	stSemaphoreCreateInfo     = 9
	stBufferCreateInfo        = 12
	stImageCreateInfo         = 14
	stImageViewCreateInfo     = 15
	stShaderModuleCreateInfo  = 16
	stShaderStageCreateInfo   = 18
	stVertexInputState        = 19
	stInputAssemblyState      = 20
	stViewportState           = 22
	stRasterizationState      = 23
	stMultisampleState        = 24
	stColorBlendState         = 26
	stDynamicState            = 27
	stGraphicsPipeline        = 28
	stPipelineLayout          = 30
	stSamplerCreateInfo       = 31
	stDescriptorSetLayout     = 32
	stDescriptorPool          = 33
	stDescriptorSetAllocate   = 34
	stWriteDescriptorSet      = 35
	stFramebufferCreateInfo   = 37
	stRenderPassCreateInfo    = 38
	stCommandPoolCreateInfo   = 39
	stCommandBufferAllocate   = 40
	stCommandBufferBegin      = 42
	stRenderPassBegin         = 43
	stImageMemoryBarrier      = 45
	stSwapchainCreateInfo     = 1000001000
	stPresentInfo             = 1000001001
	stWin32SurfaceCreateInfo  = 1000009000
	stExternalMemoryBuffer    = 1000072000
	stImportMemoryHostPointer = 1000178000
	stMemoryHostPointerProps  = 1000178001

	fmtR8G8B8A8Unorm = 37
	fmtB8G8R8A8Unorm = 44
	colorSpaceSRGB   = 0

	layoutUndefined       = 0
	layoutColorAttachment = 2
	layoutShaderRead      = 5
	layoutTransferDst     = 7
	layoutPresentSrc      = 1000001002

	memDeviceLocal  = 1
	memHostVisible  = 2
	memHostCoherent = 4

	usageTransferSrc     = 1
	usageTransferDst     = 2
	usageSampled         = 4
	usageColorAttachment = 0x10

	stageTopOfPipe     = 0x1
	stageFragment      = 0x80
	stageColorOutput   = 0x400
	stageTransfer      = 0x1000
	accessShaderRead   = 0x20
	accessColorWrite   = 0x100
	accessTransferWrit = 0x1000

	handleHostAllocation = 0x80 // VK_EXTERNAL_MEMORY_HANDLE_TYPE_HOST_ALLOCATION_BIT_EXT

	presentMailbox = 1
	presentFIFO    = 2
)

type vkExtent2D struct{ W, H uint32 }

type vkApplicationInfo struct {
	sType         uint32
	pNext         unsafe.Pointer
	appName       *byte
	appVersion    uint32
	engineName    *byte
	engineVersion uint32
	apiVersion    uint32
}

type vkInstanceCreateInfo struct {
	sType          uint32
	pNext          unsafe.Pointer
	flags          uint32
	appInfo        *vkApplicationInfo
	layerCount     uint32
	layers         unsafe.Pointer
	extensionCount uint32
	extensions     unsafe.Pointer
}

type vkDeviceQueueCreateInfo struct {
	sType      uint32
	pNext      unsafe.Pointer
	flags      uint32
	family     uint32
	count      uint32
	priorities *float32
}

type vkDeviceCreateInfo struct {
	sType          uint32
	pNext          unsafe.Pointer
	flags          uint32
	queueInfoCount uint32
	queueInfos     *vkDeviceQueueCreateInfo
	layerCount     uint32
	layers         unsafe.Pointer
	extensionCount uint32
	extensions     unsafe.Pointer
	features       unsafe.Pointer
}

type vkQueueFamilyProperties struct {
	flags, count, timestampBits uint32
	granularity                 [3]uint32
}

type vkExtensionProperties struct {
	name    [256]byte
	version uint32
}

type vkMemoryType struct{ flags, heap uint32 }

type vkMemoryProperties struct {
	typeCount uint32
	types     [32]vkMemoryType
	heapCount uint32
	heaps     [16]struct {
		size  uint64
		flags uint32
	}
}

type vkSurfaceCapabilities struct {
	minImages, maxImages          uint32
	current, minExtent, maxExtent vkExtent2D
	maxLayers                     uint32
	transforms, transform, alphas uint32
	usage                         uint32
}

type vkSurfaceFormat struct{ format, colorSpace uint32 }

type vkWin32SurfaceCreateInfo struct {
	sType     uint32
	pNext     unsafe.Pointer
	flags     uint32
	hinstance uintptr
	hwnd      uintptr
}

type vkSwapchainCreateInfo struct {
	sType          uint32
	pNext          unsafe.Pointer
	flags          uint32
	surface        uintptr
	minImages      uint32
	format         uint32
	colorSpace     uint32
	extent         vkExtent2D
	layers         uint32
	usage          uint32
	sharing        uint32
	familyCount    uint32
	families       unsafe.Pointer
	preTransform   uint32
	compositeAlpha uint32
	presentMode    uint32
	clipped        uint32
	old            uintptr
}

type vkSubresourceRange struct{ aspect, baseMip, mips, baseLayer, layers uint32 }

var colorRange = vkSubresourceRange{aspect: 1, mips: 1, layers: 1}

type vkImageViewCreateInfo struct {
	sType      uint32
	pNext      unsafe.Pointer
	flags      uint32
	image      uintptr
	viewType   uint32
	format     uint32
	components [4]uint32
	subrange   vkSubresourceRange
}

type vkImageCreateInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	flags       uint32
	imageType   uint32
	format      uint32
	extent      [3]uint32
	mips        uint32
	layers      uint32
	samples     uint32
	tiling      uint32
	usage       uint32
	sharing     uint32
	familyCount uint32
	families    unsafe.Pointer
	layout      uint32
}

type vkMemoryRequirements struct {
	size, alignment uint64
	typeBits        uint32
}

type vkMemoryAllocateInfo struct {
	sType     uint32
	pNext     unsafe.Pointer
	size      uint64
	typeIndex uint32
}

type vkBufferCreateInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	flags       uint32
	size        uint64
	usage       uint32
	sharing     uint32
	familyCount uint32
	families    unsafe.Pointer
}

type vkExternalMemoryBufferCreateInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	handleTypes uint32
}

type vkImportMemoryHostPointerInfo struct {
	sType      uint32
	pNext      unsafe.Pointer
	handleType uint32
	pointer    uintptr // host memory that is not Go's
}

type vkMemoryHostPointerProperties struct {
	sType    uint32
	pNext    unsafe.Pointer
	typeBits uint32
}

type vkShaderModuleCreateInfo struct {
	sType    uint32
	pNext    unsafe.Pointer
	flags    uint32
	codeSize uintptr
	code     unsafe.Pointer
}

type vkDescriptorSetLayoutBinding struct {
	binding, descriptorType, count, stages uint32
	samplers                               unsafe.Pointer
}

type vkDescriptorSetLayoutCreateInfo struct {
	sType        uint32
	pNext        unsafe.Pointer
	flags        uint32
	bindingCount uint32
	bindings     *vkDescriptorSetLayoutBinding
}

type vkPushConstantRange struct{ stages, offset, size uint32 }

type vkPipelineLayoutCreateInfo struct {
	sType      uint32
	pNext      unsafe.Pointer
	flags      uint32
	setCount   uint32
	sets       *uintptr
	rangeCount uint32
	ranges     *vkPushConstantRange
}

type vkAttachmentDescription struct {
	flags, format, samples, load, store, stencilLoad, stencilStore, initial, final uint32
}

type vkAttachmentReference struct{ attachment, layout uint32 }

type vkSubpassDescription struct {
	flags         uint32
	bindPoint     uint32
	inputCount    uint32
	inputs        unsafe.Pointer
	colorCount    uint32
	colors        *vkAttachmentReference
	resolves      unsafe.Pointer
	depthStencil  unsafe.Pointer
	preserveCount uint32
	preserves     unsafe.Pointer
}

type vkSubpassDependency struct {
	src, dst, srcStages, dstStages, srcAccess, dstAccess, flags uint32
}

type vkRenderPassCreateInfo struct {
	sType           uint32
	pNext           unsafe.Pointer
	flags           uint32
	attachmentCount uint32
	attachments     *vkAttachmentDescription
	subpassCount    uint32
	subpasses       *vkSubpassDescription
	dependencyCount uint32
	dependencies    *vkSubpassDependency
}

type vkShaderStageCreateInfo struct {
	sType          uint32
	pNext          unsafe.Pointer
	flags          uint32
	stage          uint32
	module         uintptr
	name           *byte
	specialization unsafe.Pointer
}

type vkVertexInputState struct {
	sType          uint32
	pNext          unsafe.Pointer
	flags          uint32
	bindingCount   uint32
	bindings       unsafe.Pointer
	attributeCount uint32
	attributes     unsafe.Pointer
}

type vkInputAssemblyState struct {
	sType            uint32
	pNext            unsafe.Pointer
	flags            uint32
	topology         uint32
	primitiveRestart uint32
}

type vkViewportState struct {
	sType         uint32
	pNext         unsafe.Pointer
	flags         uint32
	viewportCount uint32
	viewports     unsafe.Pointer
	scissorCount  uint32
	scissors      unsafe.Pointer
}

type vkRasterizationState struct {
	sType                                  uint32
	pNext                                  unsafe.Pointer
	flags                                  uint32
	depthClamp, discard, polygonMode, cull uint32
	frontFace, depthBias                   uint32
	biasConstant, biasClamp, biasSlope     float32
	lineWidth                              float32
}

type vkMultisampleState struct {
	sType         uint32
	pNext         unsafe.Pointer
	flags         uint32
	samples       uint32
	sampleShading uint32
	minShading    float32
	mask          unsafe.Pointer
	alphaToCover  uint32
	alphaToOne    uint32
}

type vkColorBlendAttachment struct {
	enable, srcColor, dstColor, colorOp, srcAlpha, dstAlpha, alphaOp, writeMask uint32
}

type vkColorBlendState struct {
	sType           uint32
	pNext           unsafe.Pointer
	flags           uint32
	logicOpEnable   uint32
	logicOp         uint32
	attachmentCount uint32
	attachments     *vkColorBlendAttachment
	constants       [4]float32
}

type vkDynamicState struct {
	sType  uint32
	pNext  unsafe.Pointer
	flags  uint32
	count  uint32
	states *uint32
}

type vkGraphicsPipelineCreateInfo struct {
	sType         uint32
	pNext         unsafe.Pointer
	flags         uint32
	stageCount    uint32
	stages        *vkShaderStageCreateInfo
	vertexInput   *vkVertexInputState
	inputAssembly *vkInputAssemblyState
	tessellation  unsafe.Pointer
	viewport      *vkViewportState
	rasterization *vkRasterizationState
	multisample   *vkMultisampleState
	depthStencil  unsafe.Pointer
	colorBlend    *vkColorBlendState
	dynamic       *vkDynamicState
	layout        uintptr
	renderPass    uintptr
	subpass       uint32
	base          uintptr
	baseIndex     int32
}

type vkSamplerCreateInfo struct {
	sType                     uint32
	pNext                     unsafe.Pointer
	flags                     uint32
	magFilter, minFilter      uint32
	mipmapMode                uint32
	addressU, addressV, addrW uint32
	lodBias                   float32
	anisotropy                uint32
	maxAnisotropy             float32
	compare, compareOp        uint32
	minLod, maxLod            float32
	border                    uint32
	unnormalized              uint32
}

type vkDescriptorPoolSize struct{ descriptorType, count uint32 }

type vkDescriptorPoolCreateInfo struct {
	sType     uint32
	pNext     unsafe.Pointer
	flags     uint32
	maxSets   uint32
	sizeCount uint32
	sizes     *vkDescriptorPoolSize
}

type vkDescriptorSetAllocateInfo struct {
	sType   uint32
	pNext   unsafe.Pointer
	pool    uintptr
	count   uint32
	layouts *uintptr
}

type vkDescriptorImageInfo struct {
	sampler, view uintptr
	layout        uint32
}

type vkWriteDescriptorSet struct {
	sType          uint32
	pNext          unsafe.Pointer
	set            uintptr
	binding        uint32
	element        uint32
	count          uint32
	descriptorType uint32
	images         *vkDescriptorImageInfo
	buffers        unsafe.Pointer
	texelViews     unsafe.Pointer
}

type vkFramebufferCreateInfo struct {
	sType           uint32
	pNext           unsafe.Pointer
	flags           uint32
	renderPass      uintptr
	attachmentCount uint32
	attachments     *uintptr
	width, height   uint32
	layers          uint32
}

type vkCommandPoolCreateInfo struct {
	sType  uint32
	pNext  unsafe.Pointer
	flags  uint32
	family uint32
}

type vkCommandBufferAllocateInfo struct {
	sType uint32
	pNext unsafe.Pointer
	pool  uintptr
	level uint32
	count uint32
}

type vkCommandBufferBeginInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	flags       uint32
	inheritance unsafe.Pointer
}

type vkRect2D struct {
	x, y   int32
	extent vkExtent2D
}

type vkRenderPassBeginInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	renderPass  uintptr
	framebuffer uintptr
	area        vkRect2D
	clearCount  uint32
	clears      *[4]float32
}

type vkImageMemoryBarrier struct {
	sType                uint32
	pNext                unsafe.Pointer
	srcAccess, dstAccess uint32
	oldLayout, newLayout uint32
	srcFamily, dstFamily uint32
	image                uintptr
	subrange             vkSubresourceRange
}

type vkBufferImageCopy struct {
	offset                uint64
	rowLength, imageRows  uint32
	aspect, mip, layer, n uint32
	imageOffset           [3]int32
	extent                [3]uint32
}

type vkSubmitInfo struct {
	sType       uint32
	pNext       unsafe.Pointer
	waitCount   uint32
	waits       *uintptr
	waitStages  *uint32
	cmdCount    uint32
	cmds        *uintptr
	signalCount uint32
	signals     *uintptr
}

type vkPresentInfo struct {
	sType      uint32
	pNext      unsafe.Pointer
	waitCount  uint32
	waits      *uintptr
	count      uint32
	swapchains *uintptr
	indices    *uint32
	results    unsafe.Pointer
}

type vkViewport struct{ x, y, w, h, minDepth, maxDepth float32 }

type vkFenceCreateInfo struct {
	sType uint32
	pNext unsafe.Pointer
	flags uint32
}

// vkFuncs are the functions of vulkan-1.dll that the viewer calls, by name.
var vkFuncs = []string{
	"vkCreateInstance", "vkDestroyInstance", "vkEnumeratePhysicalDevices", "vkGetPhysicalDeviceProperties",
	"vkGetPhysicalDeviceQueueFamilyProperties", "vkGetPhysicalDeviceMemoryProperties",
	"vkEnumerateDeviceExtensionProperties", "vkCreateDevice", "vkDestroyDevice", "vkGetDeviceQueue",
	"vkGetDeviceProcAddr", "vkDeviceWaitIdle",
	"vkCreateWin32SurfaceKHR", "vkDestroySurfaceKHR", "vkGetPhysicalDeviceSurfaceSupportKHR",
	"vkGetPhysicalDeviceSurfaceCapabilitiesKHR", "vkGetPhysicalDeviceSurfaceFormatsKHR",
	"vkGetPhysicalDeviceSurfacePresentModesKHR",
	"vkCreateSwapchainKHR", "vkDestroySwapchainKHR", "vkGetSwapchainImagesKHR", "vkAcquireNextImageKHR", "vkQueuePresentKHR",
	"vkCreateImage", "vkDestroyImage", "vkGetImageMemoryRequirements", "vkBindImageMemory",
	"vkCreateImageView", "vkDestroyImageView",
	"vkCreateBuffer", "vkDestroyBuffer", "vkGetBufferMemoryRequirements", "vkBindBufferMemory",
	"vkAllocateMemory", "vkFreeMemory", "vkMapMemory",
	"vkCreateShaderModule", "vkDestroyShaderModule", "vkCreateDescriptorSetLayout", "vkDestroyDescriptorSetLayout",
	"vkCreatePipelineLayout", "vkDestroyPipelineLayout", "vkCreateRenderPass", "vkDestroyRenderPass",
	"vkCreateGraphicsPipelines", "vkDestroyPipeline", "vkCreateSampler", "vkDestroySampler",
	"vkCreateDescriptorPool", "vkDestroyDescriptorPool", "vkAllocateDescriptorSets", "vkUpdateDescriptorSets",
	"vkCreateFramebuffer", "vkDestroyFramebuffer",
	"vkCreateCommandPool", "vkDestroyCommandPool", "vkAllocateCommandBuffers", "vkResetCommandBuffer",
	"vkBeginCommandBuffer", "vkEndCommandBuffer", "vkCmdPipelineBarrier", "vkCmdCopyBufferToImage", "vkCmdCopyImageToBuffer",
	"vkCmdBeginRenderPass", "vkCmdEndRenderPass", "vkCmdBindPipeline", "vkCmdBindDescriptorSets",
	"vkCmdPushConstants", "vkCmdSetViewport", "vkCmdSetScissor", "vkCmdDraw",
	"vkCreateFence", "vkDestroyFence", "vkWaitForFences", "vkResetFences",
	"vkCreateSemaphore", "vkDestroySemaphore", "vkQueueSubmit", "vkQueueWaitIdle",
	"vkGetPhysicalDeviceProperties2",
}

var vkFn = map[string]uintptr{}

// loadVulkan finds the functions of vulkan-1.dll (vkFuncs).
var loadVulkan = sync.OnceValue(func() error {
	dll := windows.NewLazySystemDLL("vulkan-1.dll")
	if err := dll.Load(); err != nil {
		return fmt.Errorf("screen: no Vulkan (vulkan-1.dll): %w", err)
	}
	for _, name := range vkFuncs {
		p := dll.NewProc(name)
		if err := p.Find(); err != nil {
			return fmt.Errorf("screen: vulkan-1.dll: %w", err)
		}
		vkFn[name] = p.Addr()
	}
	return nil
})

// vk calls the Vulkan function of name. Its pointers stay where they are for
// the call (uintptrescapes: what they point to is on the heap).
//
//go:uintptrescapes
func vk(name string, args ...uintptr) int32 {
	r, _, _ := syscall.SyscallN(vkFn[name], args...)
	return int32(r)
}

//go:uintptrescapes
func vkCall(fn uintptr, args ...uintptr) int32 {
	r, _, _ := syscall.SyscallN(fn, args...)
	return int32(r)
}

func vkErr(what string, r int32) error {
	if r == vkSuccess {
		return nil
	}
	return fmt.Errorf("screen: %s: VkResult %d", what, r)
}

// memAt is the n bytes at addr, memory that is not Go's.
func memAt(addr uintptr, n uint64) []byte {
	return unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&addr))), n)
}

func cstr(s string) *byte {
	b, _ := windows.BytePtrFromString(s)
	return b
}

func cstrs(ss []string) (unsafe.Pointer, uint32) {
	if len(ss) == 0 {
		return nil, 0
	}
	p := make([]*byte, len(ss))
	for i, s := range ss {
		p[i] = cstr(s)
	}
	return unsafe.Pointer(&p[0]), uint32(len(p))
}

// frameSource is a buffer of the screen, as the GPU reads it: the view
// imported as a buffer, or nothing (staging).
type frameSource struct {
	addr uintptr
	size uint64
	buf  uintptr
	mem  uintptr
}

// renderer draws frames into a window's swapchain.
type renderer struct {
	inst, phys, dev, queue uintptr
	family                 uint32
	memProps               vkMemoryProperties
	hostPointer            uintptr  // vkGetMemoryHostPointerPropertiesEXT, or 0
	win32Memory            bool     // imports Win32 handles of memory (the screen's, with the GPU)
	uuid                   [16]byte // the GPU's
	surface                uintptr
	name                   string // the GPU's

	swapchain  uintptr
	format     uint32
	extent     vkExtent2D
	images     []uintptr
	views      []uintptr
	fbs        []uintptr
	renderDone []uintptr
	present    uint32

	renderPass, setLayout, pipeLayout, pipeline uintptr
	sampler, descPool, descSet                  uintptr
	cmdPool, cmd, acquired, fence               uintptr

	tex struct {
		image, mem, view uintptr
		w, h, format     uint32
		layout           uint32
		ok               bool // has a frame
	}
	staging struct {
		buf, mem, addr uintptr
		size           uint64
	}
	sources map[uint32]*frameSource

	// capture, for tests: each draw copies the image it presents here
	// (the swapchain's format, rows of 4*extent.W bytes).
	capture struct {
		on       bool
		buf, mem uintptr
		addr     uintptr
		size     uint64
		pixels   []byte
		w, h     uint32
	}
}

func newRenderer(hinstance, hwnd uintptr) (*renderer, error) {
	if err := loadVulkan(); err != nil {
		return nil, err
	}
	r := &renderer{sources: map[uint32]*frameSource{}}
	if err := r.init(hinstance, hwnd); err != nil {
		r.destroy()
		return nil, err
	}
	return r, nil
}

func (r *renderer) init(hinstance, hwnd uintptr) error {
	app := &vkApplicationInfo{sType: stApplicationInfo, appName: cstr("bacon"), engineName: cstr("bacon"), apiVersion: 1<<22 | 1<<12}
	exts, n := cstrs([]string{"VK_KHR_surface", "VK_KHR_win32_surface"})
	ici := &vkInstanceCreateInfo{sType: stInstanceCreateInfo, appInfo: app, extensionCount: n, extensions: exts}
	if err := vkErr("vkCreateInstance", vk("vkCreateInstance", uintptr(unsafe.Pointer(ici)), 0, uintptr(unsafe.Pointer(&r.inst)))); err != nil {
		return err
	}
	sci := &vkWin32SurfaceCreateInfo{sType: stWin32SurfaceCreateInfo, hinstance: hinstance, hwnd: hwnd}
	if err := vkErr("vkCreateWin32SurfaceKHR", vk("vkCreateWin32SurfaceKHR", r.inst, uintptr(unsafe.Pointer(sci)), 0, uintptr(unsafe.Pointer(&r.surface)))); err != nil {
		return err
	}
	if err := r.pickDevice(); err != nil {
		return err
	}
	vk("vkGetPhysicalDeviceMemoryProperties", r.phys, uintptr(unsafe.Pointer(&r.memProps)))
	r.uuid = deviceUUID(r.phys)
	if err := r.makeDevice(); err != nil {
		return err
	}
	if err := r.makePipeline(); err != nil {
		return err
	}
	pci := &vkCommandPoolCreateInfo{sType: stCommandPoolCreateInfo, flags: 2 /* reset each buffer */, family: r.family}
	if err := vkErr("vkCreateCommandPool", vk("vkCreateCommandPool", r.dev, uintptr(unsafe.Pointer(pci)), 0, uintptr(unsafe.Pointer(&r.cmdPool)))); err != nil {
		return err
	}
	cai := &vkCommandBufferAllocateInfo{sType: stCommandBufferAllocate, pool: r.cmdPool, count: 1}
	if err := vkErr("vkAllocateCommandBuffers", vk("vkAllocateCommandBuffers", r.dev, uintptr(unsafe.Pointer(cai)), uintptr(unsafe.Pointer(&r.cmd)))); err != nil {
		return err
	}
	if err := vkErr("vkCreateSemaphore", vk("vkCreateSemaphore", r.dev, uintptr(unsafe.Pointer(&vkFenceCreateInfo{sType: stSemaphoreCreateInfo})), 0, uintptr(unsafe.Pointer(&r.acquired)))); err != nil {
		return err
	}
	if err := vkErr("vkCreateFence", vk("vkCreateFence", r.dev, uintptr(unsafe.Pointer(&vkFenceCreateInfo{sType: stFenceCreateInfo})), 0, uintptr(unsafe.Pointer(&r.fence)))); err != nil {
		return err
	}
	return r.makeSwapchain()
}

// pickDevice takes the first GPU with a queue that draws and presents to
// the window, a discrete one if there is one.
func (r *renderer) pickDevice() error {
	var n uint32
	vk("vkEnumeratePhysicalDevices", r.inst, uintptr(unsafe.Pointer(&n)), 0)
	if n == 0 {
		return errors.New("screen: no Vulkan device")
	}
	devs := make([]uintptr, n)
	vk("vkEnumeratePhysicalDevices", r.inst, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&devs[0])))
	best := -1
	for _, d := range devs[:n] {
		var nf uint32
		vk("vkGetPhysicalDeviceQueueFamilyProperties", d, uintptr(unsafe.Pointer(&nf)), 0)
		if nf == 0 {
			continue
		}
		fams := make([]vkQueueFamilyProperties, nf)
		vk("vkGetPhysicalDeviceQueueFamilyProperties", d, uintptr(unsafe.Pointer(&nf)), uintptr(unsafe.Pointer(&fams[0])))
		for i, f := range fams[:nf] {
			var ok uint32
			vk("vkGetPhysicalDeviceSurfaceSupportKHR", d, uintptr(i), r.surface, uintptr(unsafe.Pointer(&ok)))
			if f.flags&1 == 0 || ok == 0 {
				continue
			}
			props := make([]byte, 1024) // VkPhysicalDeviceProperties: 824 bytes
			vk("vkGetPhysicalDeviceProperties", d, uintptr(unsafe.Pointer(&props[0])))
			score := 1
			if t := le.Uint32(props[16:]); t == 2 { // discrete
				score = 2
			}
			if score > best {
				best = score
				r.phys, r.family = d, uint32(i)
				name := props[20 : 20+256]
				for j, c := range name {
					if c == 0 {
						name = name[:j]
						break
					}
				}
				r.name = string(name)
			}
			break
		}
	}
	if best < 0 {
		return errors.New("screen: no Vulkan device draws into the window")
	}
	return nil
}

func (r *renderer) hasExtension(name string) bool {
	var n uint32
	vk("vkEnumerateDeviceExtensionProperties", r.phys, 0, uintptr(unsafe.Pointer(&n)), 0)
	if n == 0 {
		return false
	}
	exts := make([]vkExtensionProperties, n)
	vk("vkEnumerateDeviceExtensionProperties", r.phys, 0, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&exts[0])))
	for _, e := range exts[:n] {
		s := e.name[:]
		for j, c := range s {
			if c == 0 {
				s = s[:j]
				break
			}
		}
		if string(s) == name {
			return true
		}
	}
	return false
}

func (r *renderer) makeDevice() error {
	names := []string{"VK_KHR_swapchain"}
	host := r.hasExtension("VK_EXT_external_memory_host") && r.hasExtension("VK_KHR_external_memory")
	if host {
		names = append(names, "VK_KHR_external_memory", "VK_EXT_external_memory_host")
	}
	if r.win32Memory = r.hasExtension("VK_KHR_external_memory_win32"); r.win32Memory {
		names = append(names, "VK_KHR_external_memory_win32")
	}
	exts, n := cstrs(names)
	prio := new(float32)
	*prio = 1
	q := &vkDeviceQueueCreateInfo{sType: stDeviceQueueCreateInfo, family: r.family, count: 1, priorities: prio}
	dci := &vkDeviceCreateInfo{sType: stDeviceCreateInfo, queueInfoCount: 1, queueInfos: q, extensionCount: n, extensions: exts}
	if err := vkErr("vkCreateDevice", vk("vkCreateDevice", r.phys, uintptr(unsafe.Pointer(dci)), 0, uintptr(unsafe.Pointer(&r.dev)))); err != nil {
		return err
	}
	vk("vkGetDeviceQueue", r.dev, uintptr(r.family), 0, uintptr(unsafe.Pointer(&r.queue)))
	if host {
		name := cstr("vkGetMemoryHostPointerPropertiesEXT")
		f, _, _ := syscall.SyscallN(vkFn["vkGetDeviceProcAddr"], r.dev, uintptr(unsafe.Pointer(name)))
		r.hostPointer = f
	}
	return nil
}

// memoryType is the index of a memory type of bits with flags, or -1.
func (r *renderer) memoryType(bits, flags uint32) int {
	for i := uint32(0); i < r.memProps.typeCount; i++ {
		if bits&(1<<i) != 0 && r.memProps.types[i].flags&flags == flags {
			return int(i)
		}
	}
	return -1
}

func (r *renderer) shader(code []byte) (uintptr, error) {
	words := make([]uint32, (len(code)+3)/4) // aligned
	copy(unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(code)), code)
	ci := &vkShaderModuleCreateInfo{sType: stShaderModuleCreateInfo, codeSize: uintptr(len(code)), code: unsafe.Pointer(&words[0])}
	var m uintptr
	return m, vkErr("vkCreateShaderModule", vk("vkCreateShaderModule", r.dev, uintptr(unsafe.Pointer(ci)), 0, uintptr(unsafe.Pointer(&m))))
}

func (r *renderer) makePipeline() error {
	// The render pass: the swapchain's image, cleared to black, presented.
	att := &vkAttachmentDescription{format: r.surfaceFormat().format, samples: 1, load: 1 /* clear */, store: 0, stencilLoad: 2, stencilStore: 1,
		initial: layoutUndefined, final: layoutPresentSrc}
	r.format = att.format
	ref := &vkAttachmentReference{attachment: 0, layout: layoutColorAttachment}
	sub := &vkSubpassDescription{colorCount: 1, colors: ref}
	dep := &vkSubpassDependency{src: ^uint32(0), dst: 0, srcStages: stageColorOutput, dstStages: stageColorOutput, dstAccess: accessColorWrite}
	rpi := &vkRenderPassCreateInfo{sType: stRenderPassCreateInfo, attachmentCount: 1, attachments: att, subpassCount: 1, subpasses: sub, dependencyCount: 1, dependencies: dep}
	if err := vkErr("vkCreateRenderPass", vk("vkCreateRenderPass", r.dev, uintptr(unsafe.Pointer(rpi)), 0, uintptr(unsafe.Pointer(&r.renderPass)))); err != nil {
		return err
	}
	// The frame, a combined image sampler; the corners, push constants.
	bind := &vkDescriptorSetLayoutBinding{binding: 0, descriptorType: 1 /* combined image sampler */, count: 1, stages: 0x10 /* fragment */}
	dsl := &vkDescriptorSetLayoutCreateInfo{sType: stDescriptorSetLayout, bindingCount: 1, bindings: bind}
	if err := vkErr("vkCreateDescriptorSetLayout", vk("vkCreateDescriptorSetLayout", r.dev, uintptr(unsafe.Pointer(dsl)), 0, uintptr(unsafe.Pointer(&r.setLayout)))); err != nil {
		return err
	}
	layouts := &r.setLayout
	pcr := &vkPushConstantRange{stages: 1 /* vertex */, size: 32}
	pli := &vkPipelineLayoutCreateInfo{sType: stPipelineLayout, setCount: 1, sets: layouts, rangeCount: 1, ranges: pcr}
	if err := vkErr("vkCreatePipelineLayout", vk("vkCreatePipelineLayout", r.dev, uintptr(unsafe.Pointer(pli)), 0, uintptr(unsafe.Pointer(&r.pipeLayout)))); err != nil {
		return err
	}
	vert, err := r.shader(vertSPV)
	if err != nil {
		return err
	}
	defer vk("vkDestroyShaderModule", r.dev, vert, 0)
	frag, err := r.shader(fragSPV)
	if err != nil {
		return err
	}
	defer vk("vkDestroyShaderModule", r.dev, frag, 0)
	main := cstr("main")
	stages := &[2]vkShaderStageCreateInfo{
		{sType: stShaderStageCreateInfo, stage: 1, module: vert, name: main},
		{sType: stShaderStageCreateInfo, stage: 0x10, module: frag, name: main},
	}
	dyn := &[2]uint32{0, 1} // viewport, scissor
	blend := &vkColorBlendAttachment{writeMask: 0xf}
	gpi := &vkGraphicsPipelineCreateInfo{
		sType:         stGraphicsPipeline,
		stageCount:    2,
		stages:        &stages[0],
		vertexInput:   &vkVertexInputState{sType: stVertexInputState},
		inputAssembly: &vkInputAssemblyState{sType: stInputAssemblyState, topology: 4 /* triangle strip */},
		viewport:      &vkViewportState{sType: stViewportState, viewportCount: 1, scissorCount: 1},
		rasterization: &vkRasterizationState{sType: stRasterizationState, lineWidth: 1},
		multisample:   &vkMultisampleState{sType: stMultisampleState, samples: 1},
		colorBlend:    &vkColorBlendState{sType: stColorBlendState, attachmentCount: 1, attachments: blend},
		dynamic:       &vkDynamicState{sType: stDynamicState, count: 2, states: &dyn[0]},
		layout:        r.pipeLayout,
		renderPass:    r.renderPass,
		baseIndex:     -1,
	}
	if err := vkErr("vkCreateGraphicsPipelines", vk("vkCreateGraphicsPipelines", r.dev, 0, 1, uintptr(unsafe.Pointer(gpi)), 0, uintptr(unsafe.Pointer(&r.pipeline)))); err != nil {
		return err
	}
	si := &vkSamplerCreateInfo{sType: stSamplerCreateInfo, magFilter: 1, minFilter: 1, addressU: 2, addressV: 2, addrW: 2, maxLod: 0.25}
	if err := vkErr("vkCreateSampler", vk("vkCreateSampler", r.dev, uintptr(unsafe.Pointer(si)), 0, uintptr(unsafe.Pointer(&r.sampler)))); err != nil {
		return err
	}
	size := &vkDescriptorPoolSize{descriptorType: 1, count: 1}
	dpi := &vkDescriptorPoolCreateInfo{sType: stDescriptorPool, maxSets: 1, sizeCount: 1, sizes: size}
	if err := vkErr("vkCreateDescriptorPool", vk("vkCreateDescriptorPool", r.dev, uintptr(unsafe.Pointer(dpi)), 0, uintptr(unsafe.Pointer(&r.descPool)))); err != nil {
		return err
	}
	dai := &vkDescriptorSetAllocateInfo{sType: stDescriptorSetAllocate, pool: r.descPool, count: 1, layouts: layouts}
	return vkErr("vkAllocateDescriptorSets", vk("vkAllocateDescriptorSets", r.dev, uintptr(unsafe.Pointer(dai)), uintptr(unsafe.Pointer(&r.descSet))))
}

// surfaceFormat is the swapchain's format: BGRA or RGBA, sRGB colors stored
// as they come (the frames are sRGB already).
func (r *renderer) surfaceFormat() vkSurfaceFormat {
	var n uint32
	vk("vkGetPhysicalDeviceSurfaceFormatsKHR", r.phys, r.surface, uintptr(unsafe.Pointer(&n)), 0)
	if n == 0 {
		return vkSurfaceFormat{format: fmtB8G8R8A8Unorm}
	}
	fs := make([]vkSurfaceFormat, n)
	vk("vkGetPhysicalDeviceSurfaceFormatsKHR", r.phys, r.surface, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&fs[0])))
	for _, want := range []uint32{fmtB8G8R8A8Unorm, fmtR8G8B8A8Unorm} {
		for _, f := range fs[:n] {
			if f.format == want && f.colorSpace == colorSpaceSRGB {
				return f
			}
		}
	}
	return fs[0]
}

// makeSwapchain makes (again) the swapchain for the window's size. An empty
// window (minimized) has none.
func (r *renderer) makeSwapchain() error {
	vk("vkDeviceWaitIdle", r.dev)
	var caps vkSurfaceCapabilities
	if err := vkErr("vkGetPhysicalDeviceSurfaceCapabilitiesKHR", vk("vkGetPhysicalDeviceSurfaceCapabilitiesKHR", r.phys, r.surface, uintptr(unsafe.Pointer(&caps)))); err != nil {
		return err
	}
	ext := caps.current
	if ext.W == ^uint32(0) {
		ext = caps.minExtent
	}
	old := r.swapchain
	r.dropSwapchainImages()
	r.extent = ext
	if ext.W == 0 || ext.H == 0 {
		if old != 0 {
			vk("vkDestroySwapchainKHR", r.dev, old, 0)
		}
		r.swapchain = 0
		return nil
	}
	if r.present == 0 {
		r.present = presentFIFO
		var n uint32
		vk("vkGetPhysicalDeviceSurfacePresentModesKHR", r.phys, r.surface, uintptr(unsafe.Pointer(&n)), 0)
		if n > 0 {
			modes := make([]uint32, n)
			vk("vkGetPhysicalDeviceSurfacePresentModesKHR", r.phys, r.surface, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&modes[0])))
			for _, m := range modes[:n] {
				if m == presentMailbox {
					r.present = presentMailbox
				}
			}
		}
	}
	images := caps.minImages + 1
	if caps.maxImages > 0 && images > caps.maxImages {
		images = caps.maxImages
	}
	alpha := uint32(1) // opaque
	if caps.alphas&alpha == 0 {
		for alpha = 1; caps.alphas&alpha == 0 && alpha < 16; alpha <<= 1 {
		}
	}
	usage := uint32(usageColorAttachment)
	if caps.usage&usageTransferSrc != 0 {
		usage |= usageTransferSrc // for capture
	}
	sci := &vkSwapchainCreateInfo{sType: stSwapchainCreateInfo, surface: r.surface, minImages: images, format: r.format, colorSpace: colorSpaceSRGB,
		extent: ext, layers: 1, usage: usage, preTransform: caps.transform, compositeAlpha: alpha,
		presentMode: r.present, clipped: 1, old: old}
	err := vkErr("vkCreateSwapchainKHR", vk("vkCreateSwapchainKHR", r.dev, uintptr(unsafe.Pointer(sci)), 0, uintptr(unsafe.Pointer(&r.swapchain))))
	if old != 0 {
		vk("vkDestroySwapchainKHR", r.dev, old, 0)
	}
	if err != nil {
		r.swapchain = 0
		return err
	}
	var n uint32
	vk("vkGetSwapchainImagesKHR", r.dev, r.swapchain, uintptr(unsafe.Pointer(&n)), 0)
	r.images = make([]uintptr, n)
	vk("vkGetSwapchainImagesKHR", r.dev, r.swapchain, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&r.images[0])))
	for _, img := range r.images {
		vci := &vkImageViewCreateInfo{sType: stImageViewCreateInfo, image: img, viewType: 1, format: r.format, subrange: colorRange}
		var view, fb, sem uintptr
		if err := vkErr("vkCreateImageView", vk("vkCreateImageView", r.dev, uintptr(unsafe.Pointer(vci)), 0, uintptr(unsafe.Pointer(&view)))); err != nil {
			return err
		}
		r.views = append(r.views, view)
		fci := &vkFramebufferCreateInfo{sType: stFramebufferCreateInfo, renderPass: r.renderPass, attachmentCount: 1, attachments: &view,
			width: ext.W, height: ext.H, layers: 1}
		if err := vkErr("vkCreateFramebuffer", vk("vkCreateFramebuffer", r.dev, uintptr(unsafe.Pointer(fci)), 0, uintptr(unsafe.Pointer(&fb)))); err != nil {
			return err
		}
		r.fbs = append(r.fbs, fb)
		if err := vkErr("vkCreateSemaphore", vk("vkCreateSemaphore", r.dev, uintptr(unsafe.Pointer(&vkFenceCreateInfo{sType: stSemaphoreCreateInfo})), 0, uintptr(unsafe.Pointer(&sem)))); err != nil {
			return err
		}
		r.renderDone = append(r.renderDone, sem)
	}
	return nil
}

func (r *renderer) dropSwapchainImages() {
	for _, fb := range r.fbs {
		vk("vkDestroyFramebuffer", r.dev, fb, 0)
	}
	for _, v := range r.views {
		vk("vkDestroyImageView", r.dev, v, 0)
	}
	for _, s := range r.renderDone {
		vk("vkDestroySemaphore", r.dev, s, 0)
	}
	r.fbs, r.views, r.renderDone, r.images = nil, nil, nil, nil
}

// addSource makes a buffer of the screen known to the GPU: its view,
// imported as host memory if the GPU can.
func (r *renderer) addSource(id uint32, addr uintptr, size uint64) {
	s := &frameSource{addr: addr, size: size}
	r.sources[id] = s
	if r.hostPointer == 0 || addr == 0 || size == 0 {
		return
	}
	ext := &vkExternalMemoryBufferCreateInfo{sType: stExternalMemoryBuffer, handleTypes: handleHostAllocation}
	bci := &vkBufferCreateInfo{sType: stBufferCreateInfo, pNext: unsafe.Pointer(ext), size: size, usage: usageTransferSrc}
	if vk("vkCreateBuffer", r.dev, uintptr(unsafe.Pointer(bci)), 0, uintptr(unsafe.Pointer(&s.buf))) != vkSuccess {
		s.buf = 0
		return
	}
	var req vkMemoryRequirements
	vk("vkGetBufferMemoryRequirements", r.dev, s.buf, uintptr(unsafe.Pointer(&req)))
	props := &vkMemoryHostPointerProperties{sType: stMemoryHostPointerProps}
	t := -1
	if vkCall(r.hostPointer, r.dev, handleHostAllocation, addr, uintptr(unsafe.Pointer(props))) == vkSuccess {
		t = r.memoryType(req.typeBits&props.typeBits, 0)
	}
	imp := &vkImportMemoryHostPointerInfo{sType: stImportMemoryHostPointer, handleType: handleHostAllocation, pointer: addr}
	ai := &vkMemoryAllocateInfo{sType: stMemoryAllocateInfo, pNext: unsafe.Pointer(imp), size: size, typeIndex: uint32(t)}
	if t < 0 || req.size > size || vk("vkAllocateMemory", r.dev, uintptr(unsafe.Pointer(ai)), 0, uintptr(unsafe.Pointer(&s.mem))) != vkSuccess {
		vk("vkDestroyBuffer", r.dev, s.buf, 0)
		s.buf, s.mem = 0, 0
		return
	}
	if vk("vkBindBufferMemory", r.dev, s.buf, s.mem, 0) != vkSuccess {
		r.freeSource(s)
	}
}

func (r *renderer) freeSource(s *frameSource) {
	if s.buf != 0 {
		vk("vkDestroyBuffer", r.dev, s.buf, 0)
	}
	if s.mem != 0 {
		vk("vkFreeMemory", r.dev, s.mem, 0)
	}
	s.buf, s.mem = 0, 0
}

// dropSource forgets a buffer, before its view goes: nothing of the GPU
// reads it then (each frame waits for the GPU).
func (r *renderer) dropSource(id uint32) {
	if s, ok := r.sources[id]; ok {
		r.freeSource(s)
		delete(r.sources, id)
	}
}

// imported reports whether the GPU reads the buffer id where it is.
func (r *renderer) imported(id uint32) bool {
	s := r.sources[id]
	return s != nil && s.buf != 0
}

// texture makes the frame's texture of w x h pixels of format, if it has
// another.
func (r *renderer) texture(w, h, format uint32) error {
	if r.tex.image != 0 && r.tex.w == w && r.tex.h == h && r.tex.format == format {
		return nil
	}
	vk("vkDeviceWaitIdle", r.dev)
	r.dropTexture()
	ici := &vkImageCreateInfo{sType: stImageCreateInfo, imageType: 1, format: format, extent: [3]uint32{w, h, 1}, mips: 1, layers: 1,
		samples: 1, tiling: 0, usage: usageTransferDst | usageSampled, layout: layoutUndefined}
	if err := vkErr("vkCreateImage", vk("vkCreateImage", r.dev, uintptr(unsafe.Pointer(ici)), 0, uintptr(unsafe.Pointer(&r.tex.image)))); err != nil {
		return err
	}
	var req vkMemoryRequirements
	vk("vkGetImageMemoryRequirements", r.dev, r.tex.image, uintptr(unsafe.Pointer(&req)))
	t := r.memoryType(req.typeBits, memDeviceLocal)
	if t < 0 {
		t = r.memoryType(req.typeBits, 0)
	}
	ai := &vkMemoryAllocateInfo{sType: stMemoryAllocateInfo, size: req.size, typeIndex: uint32(t)}
	if err := vkErr("vkAllocateMemory", vk("vkAllocateMemory", r.dev, uintptr(unsafe.Pointer(ai)), 0, uintptr(unsafe.Pointer(&r.tex.mem)))); err != nil {
		return err
	}
	if err := vkErr("vkBindImageMemory", vk("vkBindImageMemory", r.dev, r.tex.image, r.tex.mem, 0)); err != nil {
		return err
	}
	// R, G and B as they are in the format; A is one: X is anything.
	const swizzleOne = 6
	vci := &vkImageViewCreateInfo{sType: stImageViewCreateInfo, image: r.tex.image, viewType: 1, format: format,
		components: [4]uint32{0, 0, 0, swizzleOne}, subrange: colorRange}
	if err := vkErr("vkCreateImageView", vk("vkCreateImageView", r.dev, uintptr(unsafe.Pointer(vci)), 0, uintptr(unsafe.Pointer(&r.tex.view)))); err != nil {
		return err
	}
	r.tex.w, r.tex.h, r.tex.format, r.tex.layout = w, h, format, layoutUndefined
	ii := &vkDescriptorImageInfo{sampler: r.sampler, view: r.tex.view, layout: layoutShaderRead}
	wds := &vkWriteDescriptorSet{sType: stWriteDescriptorSet, set: r.descSet, count: 1, descriptorType: 1, images: ii}
	vk("vkUpdateDescriptorSets", r.dev, 1, uintptr(unsafe.Pointer(wds)), 0, 0)
	return nil
}

func (r *renderer) dropTexture() {
	if r.tex.view != 0 {
		vk("vkDestroyImageView", r.dev, r.tex.view, 0)
	}
	if r.tex.image != 0 {
		vk("vkDestroyImage", r.dev, r.tex.image, 0)
	}
	if r.tex.mem != 0 {
		vk("vkFreeMemory", r.dev, r.tex.mem, 0)
	}
	r.tex.view, r.tex.image, r.tex.mem, r.tex.ok = 0, 0, 0, false
}

// stagingFor is the staging buffer, of n bytes at least, mapped.
func (r *renderer) stagingFor(n uint64) error {
	if r.staging.buf != 0 && r.staging.size >= n {
		return nil
	}
	vk("vkDeviceWaitIdle", r.dev)
	if r.staging.buf != 0 {
		vk("vkDestroyBuffer", r.dev, r.staging.buf, 0)
		vk("vkFreeMemory", r.dev, r.staging.mem, 0)
		r.staging.buf, r.staging.mem = 0, 0
	}
	bci := &vkBufferCreateInfo{sType: stBufferCreateInfo, size: n, usage: usageTransferSrc}
	if err := vkErr("vkCreateBuffer", vk("vkCreateBuffer", r.dev, uintptr(unsafe.Pointer(bci)), 0, uintptr(unsafe.Pointer(&r.staging.buf)))); err != nil {
		return err
	}
	var req vkMemoryRequirements
	vk("vkGetBufferMemoryRequirements", r.dev, r.staging.buf, uintptr(unsafe.Pointer(&req)))
	t := r.memoryType(req.typeBits, memHostVisible|memHostCoherent)
	ai := &vkMemoryAllocateInfo{sType: stMemoryAllocateInfo, size: req.size, typeIndex: uint32(t)}
	if t < 0 || vk("vkAllocateMemory", r.dev, uintptr(unsafe.Pointer(ai)), 0, uintptr(unsafe.Pointer(&r.staging.mem))) != vkSuccess {
		vk("vkDestroyBuffer", r.dev, r.staging.buf, 0)
		r.staging.buf = 0
		return errors.New("screen: no memory for the staging buffer")
	}
	vk("vkBindBufferMemory", r.dev, r.staging.buf, r.staging.mem, 0)
	if err := vkErr("vkMapMemory", vk("vkMapMemory", r.dev, r.staging.mem, 0, uintptr(vkWholeSize), 0, uintptr(unsafe.Pointer(&r.staging.addr)))); err != nil {
		return err
	}
	r.staging.size = n
	return nil
}

// frameCopy is a frame to take into the texture: of the buffer id, at
// Offset, rows of Pitch bytes.
type frameCopy struct {
	id                           uint32
	format                       uint32 // DRM's
	width, height, pitch, offset uint32
}

// textureFormat is the format of the texture for a DRM format.
func textureFormat(drm uint32) uint32 {
	if drm == XBGR8888 || drm == ABGR8888 {
		return fmtR8G8B8A8Unorm
	}
	return fmtB8G8R8A8Unorm
}

// clear forgets the frame: the window is black.
func (r *renderer) clear() { r.tex.ok = false }

// takeOnly takes f into the texture without drawing: the window is not
// shown (minimized).
func (r *renderer) takeOnly(f *frameCopy) error {
	if f == nil {
		return nil
	}
	if err := r.texture(f.width, f.height, textureFormat(f.format)); err != nil {
		return err
	}
	r.tex.ok = r.takeNow(f) == nil
	return nil
}

// draw puts the frame on the window, after taking f into the texture if
// there is one, its corners showing the points of the frame that uv says
// (top left, top right, bottom left, bottom right). It returns when the GPU
// is done.
func (r *renderer) draw(f *frameCopy, uv [8]float32) error {
	if f != nil {
		if err := r.texture(f.width, f.height, textureFormat(f.format)); err != nil {
			return err
		}
	}
	if r.swapchain == 0 {
		if err := r.makeSwapchain(); err != nil || r.swapchain == 0 {
			if f != nil {
				r.tex.ok = r.takeNow(f) == nil
			}
			return err
		}
	}
	// Not for ever: a window that the system does not show (minimized)
	// may have no image to give.
	const acquireTimeout, vkNotReady, vkTimeout = 100_000_000, 1, 2
	var idx uint32
	res := vk("vkAcquireNextImageKHR", r.dev, r.swapchain, acquireTimeout, r.acquired, 0, uintptr(unsafe.Pointer(&idx)))
	if res == vkErrorOutOfDate {
		if err := r.makeSwapchain(); err != nil || r.swapchain == 0 {
			if f != nil {
				r.tex.ok = r.takeNow(f) == nil
			}
			return err
		}
		res = vk("vkAcquireNextImageKHR", r.dev, r.swapchain, acquireTimeout, r.acquired, 0, uintptr(unsafe.Pointer(&idx)))
	}
	if res == vkTimeout || res == vkNotReady {
		if f != nil {
			r.tex.ok = r.takeNow(f) == nil
		}
		return nil
	}
	if res != vkSuccess && res != vkSuboptimal {
		return vkErr("vkAcquireNextImageKHR", res)
	}
	cmd := r.cmd
	vk("vkResetCommandBuffer", cmd, 0)
	vk("vkBeginCommandBuffer", cmd, uintptr(unsafe.Pointer(&vkCommandBufferBeginInfo{sType: stCommandBufferBegin, flags: 1 /* one time */})))
	if f != nil && r.recordCopy(f) {
		r.tex.ok = true
	}
	clear := &[4]float32{0, 0, 0, 1}
	rbi := &vkRenderPassBeginInfo{sType: stRenderPassBegin, renderPass: r.renderPass, framebuffer: r.fbs[idx],
		area: vkRect2D{extent: r.extent}, clearCount: 1, clears: clear}
	vk("vkCmdBeginRenderPass", cmd, uintptr(unsafe.Pointer(rbi)), 0)
	if r.tex.ok && r.tex.layout == layoutShaderRead {
		vk("vkCmdBindPipeline", cmd, 0, r.pipeline)
		set := &r.descSet
		vk("vkCmdBindDescriptorSets", cmd, 0, r.pipeLayout, 0, 1, uintptr(unsafe.Pointer(set)), 0, 0)
		pc := &uv
		vk("vkCmdPushConstants", cmd, r.pipeLayout, 1, 0, 32, uintptr(unsafe.Pointer(pc)))
		vp := &vkViewport{w: float32(r.extent.W), h: float32(r.extent.H), maxDepth: 1}
		vk("vkCmdSetViewport", cmd, 0, 1, uintptr(unsafe.Pointer(vp)))
		sc := &vkRect2D{extent: r.extent}
		vk("vkCmdSetScissor", cmd, 0, 1, uintptr(unsafe.Pointer(sc)))
		vk("vkCmdDraw", cmd, 4, 1, 0, 0)
	}
	vk("vkCmdEndRenderPass", cmd)
	captured := r.capture.on && r.recordCapture(r.images[idx])
	vk("vkEndCommandBuffer", cmd)
	waitStage := new(uint32)
	*waitStage = stageColorOutput
	cmds := &r.cmd
	waits := &r.acquired
	signal := &r.renderDone[idx]
	si := &vkSubmitInfo{sType: stSubmitInfo, waitCount: 1, waits: waits, waitStages: waitStage, cmdCount: 1, cmds: cmds, signalCount: 1, signals: signal}
	vk("vkResetFences", r.dev, 1, uintptr(unsafe.Pointer(&r.fence)))
	if err := vkErr("vkQueueSubmit", vk("vkQueueSubmit", r.queue, 1, uintptr(unsafe.Pointer(si)), r.fence)); err != nil {
		return err
	}
	sw := &r.swapchain
	index := &idx
	pi := &vkPresentInfo{sType: stPresentInfo, waitCount: 1, waits: signal, count: 1, swapchains: sw, indices: index}
	pres := vk("vkQueuePresentKHR", r.queue, uintptr(unsafe.Pointer(pi)))
	vk("vkWaitForFences", r.dev, 1, uintptr(unsafe.Pointer(&r.fence)), 1, uintptr(^uint64(0)))
	if captured {
		n := uint64(r.extent.W) * uint64(r.extent.H) * 4
		r.capture.pixels = append(r.capture.pixels[:0], memAt(r.capture.addr, n)...)
		r.capture.w, r.capture.h = r.extent.W, r.extent.H
	}
	if pres == vkErrorOutOfDate || pres == vkSuboptimal {
		return r.makeSwapchain()
	}
	if pres != vkSuccess {
		return vkErr("vkQueuePresentKHR", pres)
	}
	return nil
}

// takeNow takes f into the texture, without drawing (no swapchain: the
// window is minimized), so that it is there when the window is back.
func (r *renderer) takeNow(f *frameCopy) error {
	vk("vkResetCommandBuffer", r.cmd, 0)
	vk("vkBeginCommandBuffer", r.cmd, uintptr(unsafe.Pointer(&vkCommandBufferBeginInfo{sType: stCommandBufferBegin, flags: 1})))
	ok := r.recordCopy(f)
	vk("vkEndCommandBuffer", r.cmd)
	cmds := &r.cmd
	si := &vkSubmitInfo{sType: stSubmitInfo, cmdCount: 1, cmds: cmds}
	vk("vkResetFences", r.dev, 1, uintptr(unsafe.Pointer(&r.fence)))
	if err := vkErr("vkQueueSubmit", vk("vkQueueSubmit", r.queue, 1, uintptr(unsafe.Pointer(si)), r.fence)); err != nil {
		return err
	}
	vk("vkWaitForFences", r.dev, 1, uintptr(unsafe.Pointer(&r.fence)), 1, uintptr(^uint64(0)))
	if !ok {
		return errors.New("screen: frame outside its buffer")
	}
	return nil
}

// recordCopy records the copy of f into the texture, and the barriers
// around it. It reports false if f is not in its buffer.
func (r *renderer) recordCopy(f *frameCopy) bool {
	s := r.sources[f.id]
	if s == nil || f.height == 0 || f.pitch < 4*f.width || f.offset%4 != 0 || f.pitch%4 != 0 {
		return false
	}
	end := uint64(f.offset) + uint64(f.pitch)*uint64(f.height-1) + 4*uint64(f.width)
	if end > s.size {
		return false
	}
	if s.buf == 0 && s.addr == 0 {
		return false // the GPU's memory, which this GPU could not import
	}
	src, region := s.buf, vkBufferImageCopy{offset: uint64(f.offset), rowLength: f.pitch / 4, n: 1, aspect: 1,
		extent: [3]uint32{f.width, f.height, 1}}
	if src == 0 {
		// Through the staging buffer: the rows of the frame, packed.
		row := 4 * uint64(f.width)
		if r.stagingFor(row*uint64(f.height)) != nil {
			return false
		}
		dst := memAt(r.staging.addr, row*uint64(f.height))
		mem := memAt(s.addr, s.size)
		for y := uint64(0); y < uint64(f.height); y++ {
			o := uint64(f.offset) + y*uint64(f.pitch)
			copy(dst[y*row:(y+1)*row], mem[o:o+row])
		}
		src, region.offset, region.rowLength = r.staging.buf, 0, f.width
	}
	r.barrier(r.tex.layout, layoutTransferDst, stageFragment|stageTopOfPipe, stageTransfer, accessShaderRead, accessTransferWrit)
	vk("vkCmdCopyBufferToImage", r.cmd, src, r.tex.image, layoutTransferDst, 1, uintptr(unsafe.Pointer(&region)))
	r.barrier(layoutTransferDst, layoutShaderRead, stageTransfer, stageFragment, accessTransferWrit, accessShaderRead)
	r.tex.layout = layoutShaderRead
	return true
}

func (r *renderer) barrier(from, to, srcStages, dstStages, srcAccess, dstAccess uint32) {
	r.imageBarrier(r.tex.image, from, to, srcStages, dstStages, srcAccess, dstAccess)
}

func (r *renderer) imageBarrier(image uintptr, from, to, srcStages, dstStages, srcAccess, dstAccess uint32) {
	if from == layoutUndefined {
		srcAccess = 0
	}
	b := &vkImageMemoryBarrier{sType: stImageMemoryBarrier, srcAccess: srcAccess, dstAccess: dstAccess, oldLayout: from, newLayout: to,
		srcFamily: vkQueueFamilyNone, dstFamily: vkQueueFamilyNone, image: image, subrange: colorRange}
	vk("vkCmdPipelineBarrier", r.cmd, uintptr(srcStages), uintptr(dstStages), 0, 0, 0, 0, 0, 1, uintptr(unsafe.Pointer(b)))
}

// recordCapture records the copy of the swapchain's image into the
// capture's buffer, for tests. It reports false if it cannot.
func (r *renderer) recordCapture(image uintptr) bool {
	n := uint64(r.extent.W) * uint64(r.extent.H) * 4
	if r.capture.size < n {
		vk("vkDeviceWaitIdle", r.dev)
		if r.capture.buf != 0 {
			vk("vkDestroyBuffer", r.dev, r.capture.buf, 0)
			vk("vkFreeMemory", r.dev, r.capture.mem, 0)
			r.capture.buf, r.capture.mem, r.capture.size = 0, 0, 0
		}
		bci := &vkBufferCreateInfo{sType: stBufferCreateInfo, size: n, usage: usageTransferDst}
		if vk("vkCreateBuffer", r.dev, uintptr(unsafe.Pointer(bci)), 0, uintptr(unsafe.Pointer(&r.capture.buf))) != vkSuccess {
			return false
		}
		var req vkMemoryRequirements
		vk("vkGetBufferMemoryRequirements", r.dev, r.capture.buf, uintptr(unsafe.Pointer(&req)))
		t := r.memoryType(req.typeBits, memHostVisible|memHostCoherent)
		ai := &vkMemoryAllocateInfo{sType: stMemoryAllocateInfo, size: req.size, typeIndex: uint32(t)}
		if t < 0 || vk("vkAllocateMemory", r.dev, uintptr(unsafe.Pointer(ai)), 0, uintptr(unsafe.Pointer(&r.capture.mem))) != vkSuccess {
			vk("vkDestroyBuffer", r.dev, r.capture.buf, 0)
			r.capture.buf = 0
			return false
		}
		vk("vkBindBufferMemory", r.dev, r.capture.buf, r.capture.mem, 0)
		vk("vkMapMemory", r.dev, r.capture.mem, 0, uintptr(vkWholeSize), 0, uintptr(unsafe.Pointer(&r.capture.addr)))
		r.capture.size = n
	}
	const layoutTransferSrc, accessTransferRead = 6, 0x800
	r.imageBarrier(image, layoutPresentSrc, layoutTransferSrc, stageColorOutput, stageTransfer, accessColorWrite, accessTransferRead)
	region := vkBufferImageCopy{n: 1, aspect: 1, extent: [3]uint32{r.extent.W, r.extent.H, 1}}
	vk("vkCmdCopyImageToBuffer", r.cmd, image, layoutTransferSrc, r.capture.buf, 1, uintptr(unsafe.Pointer(&region)))
	r.imageBarrier(image, layoutTransferSrc, layoutPresentSrc, stageTransfer, stageTopOfPipe, accessTransferRead, 0)
	return true
}

func (r *renderer) destroy() {
	if r.dev != 0 {
		vk("vkDeviceWaitIdle", r.dev)
		for id := range r.sources {
			r.dropSource(id)
		}
		r.dropTexture()
		for _, b := range [][2]uintptr{{r.staging.buf, r.staging.mem}, {r.capture.buf, r.capture.mem}} {
			if b[0] != 0 {
				vk("vkDestroyBuffer", r.dev, b[0], 0)
				vk("vkFreeMemory", r.dev, b[1], 0)
			}
		}
		r.dropSwapchainImages()
		if r.swapchain != 0 {
			vk("vkDestroySwapchainKHR", r.dev, r.swapchain, 0)
		}
		for _, d := range []struct {
			fn string
			h  uintptr
		}{
			{"vkDestroyFence", r.fence}, {"vkDestroySemaphore", r.acquired}, {"vkDestroyCommandPool", r.cmdPool},
			{"vkDestroyDescriptorPool", r.descPool}, {"vkDestroySampler", r.sampler}, {"vkDestroyPipeline", r.pipeline},
			{"vkDestroyPipelineLayout", r.pipeLayout}, {"vkDestroyDescriptorSetLayout", r.setLayout},
			{"vkDestroyRenderPass", r.renderPass},
		} {
			if d.h != 0 {
				vk(d.fn, r.dev, d.h, 0)
			}
		}
		vk("vkDestroyDevice", r.dev, 0)
		r.dev = 0
	}
	if r.surface != 0 {
		vk("vkDestroySurfaceKHR", r.inst, r.surface, 0)
		r.surface = 0
	}
	if r.inst != 0 {
		vk("vkDestroyInstance", r.inst, 0)
		r.inst = 0
	}
}
