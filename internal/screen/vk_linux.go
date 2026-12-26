//go:build linux && (amd64 || arm64)

package screen

import (
	_ "embed"
	"errors"
	"fmt"
	"reflect"
	"structs"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// The viewer's Vulkan: a swapchain on the X window, and two textures that a
// quad each puts on it, the screen's (turned as the device is) and the
// viewer's own (toolbar, tooltips, dialog: image.RGBA, premultiplied). A
// frame's buffer is the guest's memory, imported as host memory where the
// driver can (VK_EXT_external_memory_host), so the GPU reads it directly
// into the texture; else rows are copied through a staging buffer. Each
// draw waits for the GPU, after which the buffer is free for the guest:
// then the viewer says the frame is shown.
//
// The shaders are shaders/quad.{vert,frag}, compiled with
//
//	glslangValidator -V --target-env vulkan1.1 -o quad.vert.spv quad.vert

//go:embed shaders/quad.vert.spv
var vertSPV []byte

//go:embed shaders/quad.frag.spv
var fragSPV []byte

const vulkanLib = "libvulkan.so.1"

// Vulkan's numbers used here.
const (
	vkSuccess       = 0
	vkTimeout       = 2
	vkIncomplete    = 5
	vkSuboptimal    = 1000001003
	vkErrOutOfDate  = -1000001004
	vkAPI11         = 1<<22 | 1<<12
	vkWholeSize     = ^uint64(0)
	vkQueueIgnored  = ^uint32(0)
	vkSubpassExtern = ^uint32(0)

	stAppInfo              = 0
	stInstanceInfo         = 1
	stQueueInfo            = 2
	stDeviceInfo           = 3
	stSubmit               = 4
	stMemAlloc             = 5
	stFence                = 8
	stSemaphore            = 9
	stBuffer               = 12
	stImage                = 14
	stImageView            = 15
	stShaderModule         = 16
	stShaderStage          = 18
	stVertexInput          = 19
	stInputAssembly        = 20
	stViewportState        = 22
	stRasterization        = 23
	stMultisample          = 24
	stColorBlend           = 26
	stDynamicState         = 27
	stGraphicsPipeline     = 28
	stPipelineLayout       = 30
	stSampler              = 31
	stSetLayout            = 32
	stDescriptorPool       = 33
	stSetAlloc             = 34
	stWriteSet             = 35
	stFramebuffer          = 37
	stRenderPass           = 38
	stCommandPool          = 39
	stCommandAlloc         = 40
	stCommandBegin         = 42
	stRenderPassBegin      = 43
	stImageBarrier         = 45
	stProperties2          = 1000059001
	stSwapchain            = 1000001000
	stPresent              = 1000001001
	stXcbSurface           = 1000005000
	stExternalBuffer       = 1000072000
	stImportHostPointer    = 1000178000
	stImportMemoryFd       = 1000074000
	stMemoryFdProps        = 1000074001
	stHostPointerProps     = 1000178001
	stExternalMemHostProps = 1000178002

	fmtR8G8B8A8Unorm = 37
	fmtR8G8B8A8SRGB  = 43
	fmtB8G8R8A8Unorm = 44
	fmtB8G8R8A8SRGB  = 50

	layoutUndefined    = 0
	layoutColor        = 2
	layoutShaderRead   = 5
	layoutTransferDst  = 7
	layoutPresent      = 1000001002
	usageTransferSrc   = 1
	usageTransferDst   = 2
	usageSampled       = 4
	usageColor         = 0x10
	memDeviceLocal     = 1
	memHostVisible     = 2
	memHostCoherent    = 4
	queueGraphics      = 1
	presentFIFO        = 2
	alphaOpaque        = 1
	stageTop           = 1
	stageFragment      = 0x80
	stageColorOutput   = 0x400
	stageTransfer      = 0x1000
	accessShaderRead   = 0x20
	accessColorWrite   = 0x100
	accessTransferW    = 0x1000
	aspectColor        = 1
	shaderVertex       = 1
	shaderFragment     = 0x10
	descCombined       = 1
	handleHostAlloc    = 0x80
	handleDmabuf       = 0x200 // VK_EXTERNAL_MEMORY_HANDLE_TYPE_DMA_BUF_BIT_EXT
	deviceCPU          = 4
	extentUndefined    = ^uint32(0)
	poolResetCommand   = 2
	fenceSignaled      = 1
	beginOneTimeSubmit = 1
)

type vkExtent2D struct {
	_    structs.HostLayout
	W, H uint32
}

type vkRect2D struct {
	_      structs.HostLayout
	X, Y   int32
	Extent vkExtent2D
}

type vkSubresourceRange struct {
	_                                              structs.HostLayout
	Aspect, BaseMip, Levels, BaseLayer, LayerCount uint32
}

var colorRange = vkSubresourceRange{Aspect: aspectColor, Levels: 1, LayerCount: 1}

type vkApplicationInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	AppName    unsafe.Pointer
	AppVersion uint32
	Engine     unsafe.Pointer
	EngVersion uint32
	APIVersion uint32
}

type vkInstanceCreateInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	Flags      uint32
	App        unsafe.Pointer
	LayerCount uint32
	Layers     unsafe.Pointer
	ExtCount   uint32
	Exts       unsafe.Pointer
}

type vkXcbSurfaceCreateInfo struct {
	_      structs.HostLayout
	SType  uint32
	Next   unsafe.Pointer
	Flags  uint32
	Conn   uintptr
	Window uint32
}

type vkDeviceQueueCreateInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	Flags      uint32
	Family     uint32
	Count      uint32
	Priorities unsafe.Pointer
}

type vkDeviceCreateInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	Flags      uint32
	QueueCount uint32
	Queues     unsafe.Pointer
	LayerCount uint32
	Layers     unsafe.Pointer
	ExtCount   uint32
	Exts       unsafe.Pointer
	Features   unsafe.Pointer
}

type vkSurfaceCapabilities struct {
	_                         structs.HostLayout
	MinImages, MaxImages      uint32
	Current, MinSize, MaxSize vkExtent2D
	MaxLayers                 uint32
	Transforms, Transform     uint32
	CompositeAlpha            uint32
	Usage                     uint32
}

type vkSurfaceFormat struct {
	_                  structs.HostLayout
	Format, ColorSpace uint32
}

type vkSwapchainCreateInfo struct {
	_              structs.HostLayout
	SType          uint32
	Next           unsafe.Pointer
	Flags          uint32
	Surface        uint64
	MinImages      uint32
	Format         uint32
	ColorSpace     uint32
	Extent         vkExtent2D
	Layers         uint32
	Usage          uint32
	Sharing        uint32
	FamilyCount    uint32
	Families       unsafe.Pointer
	Transform      uint32
	CompositeAlpha uint32
	PresentMode    uint32
	Clipped        uint32
	Old            uint64
}

type vkImageViewCreateInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	Flags      uint32
	Image      uint64
	ViewType   uint32
	Format     uint32
	Components [4]uint32
	Range      vkSubresourceRange
}

type vkAttachmentDescription struct {
	_                                                        structs.HostLayout
	Flags, Format, Samples, Load, Store, SLoad, SStore, I, F uint32
}

type vkAttachmentReference struct {
	_                  structs.HostLayout
	Attachment, Layout uint32
}

type vkSubpassDescription struct {
	_             structs.HostLayout
	Flags         uint32
	BindPoint     uint32
	InputCount    uint32
	Inputs        unsafe.Pointer
	ColorCount    uint32
	Colors        unsafe.Pointer
	Resolve       unsafe.Pointer
	DepthStencil  unsafe.Pointer
	PreserveCount uint32
	Preserve      unsafe.Pointer
}

type vkSubpassDependency struct {
	_                                                  structs.HostLayout
	Src, Dst, SrcStage, DstStage, SrcAccess, DstAccess uint32
	Flags                                              uint32
}

type vkRenderPassCreateInfo struct {
	_               structs.HostLayout
	SType           uint32
	Next            unsafe.Pointer
	Flags           uint32
	AttachmentCount uint32
	Attachments     unsafe.Pointer
	SubpassCount    uint32
	Subpasses       unsafe.Pointer
	DepCount        uint32
	Deps            unsafe.Pointer
}

type vkFramebufferCreateInfo struct {
	_               structs.HostLayout
	SType           uint32
	Next            unsafe.Pointer
	Flags           uint32
	RenderPass      uint64
	AttachmentCount uint32
	Attachments     unsafe.Pointer
	W, H, Layers    uint32
}

type vkShaderModuleCreateInfo struct {
	_     structs.HostLayout
	SType uint32
	Next  unsafe.Pointer
	Flags uint32
	Size  uintptr
	Code  unsafe.Pointer
}

type vkShaderStage struct {
	_      structs.HostLayout
	SType  uint32
	Next   unsafe.Pointer
	Flags  uint32
	Stage  uint32
	Module uint64
	Name   unsafe.Pointer
	Spec   unsafe.Pointer
}

type vkVertexInputState struct {
	_            structs.HostLayout
	SType        uint32
	Next         unsafe.Pointer
	Flags        uint32
	BindingCount uint32
	Bindings     unsafe.Pointer
	AttrCount    uint32
	Attrs        unsafe.Pointer
}

type vkInputAssemblyState struct {
	_        structs.HostLayout
	SType    uint32
	Next     unsafe.Pointer
	Flags    uint32
	Topology uint32
	Restart  uint32
}

type vkViewportState struct {
	_             structs.HostLayout
	SType         uint32
	Next          unsafe.Pointer
	Flags         uint32
	ViewportCount uint32
	Viewports     unsafe.Pointer
	ScissorCount  uint32
	Scissors      unsafe.Pointer
}

type vkRasterizationState struct {
	_                                         structs.HostLayout
	SType                                     uint32
	Next                                      unsafe.Pointer
	Flags                                     uint32
	DepthClamp, Discard, Polygon, Cull, Front uint32
	DepthBias                                 uint32
	BiasConstant, BiasClamp, BiasSlope        float32
	LineWidth                                 float32
}

type vkMultisampleState struct {
	_                structs.HostLayout
	SType            uint32
	Next             unsafe.Pointer
	Flags            uint32
	Samples          uint32
	SampleShading    uint32
	MinSampleShading float32
	SampleMask       unsafe.Pointer
	AlphaToCoverage  uint32
	AlphaToOne       uint32
}

type vkColorBlendAttachment struct {
	_                                                        structs.HostLayout
	Enable, SrcColor, DstColor, ColorOp, SrcA, DstA, AlphaOp uint32
	WriteMask                                                uint32
}

type vkColorBlendState struct {
	_               structs.HostLayout
	SType           uint32
	Next            unsafe.Pointer
	Flags           uint32
	LogicOpEnable   uint32
	LogicOp         uint32
	AttachmentCount uint32
	Attachments     unsafe.Pointer
	Constants       [4]float32
}

type vkDynamicState struct {
	_      structs.HostLayout
	SType  uint32
	Next   unsafe.Pointer
	Flags  uint32
	Count  uint32
	States unsafe.Pointer
}

type vkGraphicsPipelineCreateInfo struct {
	_                                                                       structs.HostLayout
	SType                                                                   uint32
	Next                                                                    unsafe.Pointer
	Flags                                                                   uint32
	StageCount                                                              uint32
	Stages                                                                  unsafe.Pointer
	VertexInput, InputAssembly, Tessellation, Viewport, Raster, Multisample unsafe.Pointer
	DepthStencil, ColorBlend, Dynamic                                       unsafe.Pointer
	Layout                                                                  uint64
	RenderPass                                                              uint64
	Subpass                                                                 uint32
	Base                                                                    uint64
	BaseIndex                                                               int32
}

type vkPushConstantRange struct {
	_                    structs.HostLayout
	Stages, Offset, Size uint32
}

type vkPipelineLayoutCreateInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	Flags      uint32
	SetCount   uint32
	Sets       unsafe.Pointer
	PushCount  uint32
	PushRanges unsafe.Pointer
}

type vkSetLayoutBinding struct {
	_                            structs.HostLayout
	Binding, Type, Count, Stages uint32
	Samplers                     unsafe.Pointer
}

type vkSetLayoutCreateInfo struct {
	_        structs.HostLayout
	SType    uint32
	Next     unsafe.Pointer
	Flags    uint32
	Count    uint32
	Bindings unsafe.Pointer
}

type vkPoolSize struct {
	_           structs.HostLayout
	Type, Count uint32
}

type vkDescriptorPoolCreateInfo struct {
	_         structs.HostLayout
	SType     uint32
	Next      unsafe.Pointer
	Flags     uint32
	MaxSets   uint32
	SizeCount uint32
	Sizes     unsafe.Pointer
}

type vkSetAllocateInfo struct {
	_       structs.HostLayout
	SType   uint32
	Next    unsafe.Pointer
	Pool    uint64
	Count   uint32
	Layouts unsafe.Pointer
}

type vkDescriptorImageInfo struct {
	_       structs.HostLayout
	Sampler uint64
	View    uint64
	Layout  uint32
}

type vkWriteDescriptorSet struct {
	_           structs.HostLayout
	SType       uint32
	Next        unsafe.Pointer
	Set         uint64
	Binding     uint32
	Element     uint32
	Count       uint32
	Type        uint32
	Images      unsafe.Pointer
	Buffers     unsafe.Pointer
	TexelBuffer unsafe.Pointer
}

type vkSamplerCreateInfo struct {
	_                  structs.HostLayout
	SType              uint32
	Next               unsafe.Pointer
	Flags              uint32
	Mag, Min, Mipmap   uint32
	U, V, W            uint32
	LodBias            float32
	Anisotropy         uint32
	MaxAnisotropy      float32
	Compare, CompareOp uint32
	MinLod, MaxLod     float32
	Border             uint32
	Unnormalized       uint32
}

type vkImageCreateInfo struct {
	_             structs.HostLayout
	SType         uint32
	Next          unsafe.Pointer
	Flags         uint32
	ImageType     uint32
	Format        uint32
	W, H, D       uint32
	Mips, Layers  uint32
	Samples       uint32
	Tiling        uint32
	Usage         uint32
	Sharing       uint32
	FamilyCount   uint32
	Families      unsafe.Pointer
	InitialLayout uint32
}

type vkMemoryRequirements struct {
	_               structs.HostLayout
	Size, Alignment uint64
	TypeBits        uint32
}

type vkBufferCreateInfo struct {
	_           structs.HostLayout
	SType       uint32
	Next        unsafe.Pointer
	Flags       uint32
	Size        uint64
	Usage       uint32
	Sharing     uint32
	FamilyCount uint32
	Families    unsafe.Pointer
}

type vkMemoryAllocateInfo struct {
	_     structs.HostLayout
	SType uint32
	Next  unsafe.Pointer
	Size  uint64
	Type  uint32
}

type vkImportHostPointerInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	HandleType uint32
	Host       uintptr
}

type vkImportMemoryFdInfo struct {
	_          structs.HostLayout
	SType      uint32
	Next       unsafe.Pointer
	HandleType uint32
	FD         int32
}

type vkExternalBufferCreateInfo struct {
	_           structs.HostLayout
	SType       uint32
	Next        unsafe.Pointer
	HandleTypes uint32
}

type vkHostPointerProperties struct {
	_        structs.HostLayout
	SType    uint32
	Next     unsafe.Pointer
	TypeBits uint32
}

type vkCommandPoolCreateInfo struct {
	_      structs.HostLayout
	SType  uint32
	Next   unsafe.Pointer
	Flags  uint32
	Family uint32
}

type vkCommandBufferAllocateInfo struct {
	_     structs.HostLayout
	SType uint32
	Next  unsafe.Pointer
	Pool  uint64
	Level uint32
	Count uint32
}

type vkCommandBufferBeginInfo struct {
	_           structs.HostLayout
	SType       uint32
	Next        unsafe.Pointer
	Flags       uint32
	Inheritance unsafe.Pointer
}

type vkImageMemoryBarrier struct {
	_                    structs.HostLayout
	SType                uint32
	Next                 unsafe.Pointer
	SrcAccess, DstAccess uint32
	Old, New             uint32
	SrcFamily, DstFamily uint32
	Image                uint64
	Range                vkSubresourceRange
}

type vkBufferImageCopy struct {
	_                          structs.HostLayout
	Offset                     uint64
	RowLength, ImageHeight     uint32
	Aspect, Mip, Layer, Layers uint32
	X, Y, Z                    int32
	W, H, D                    uint32
}

type vkRenderPassBeginInfo struct {
	_           structs.HostLayout
	SType       uint32
	Next        unsafe.Pointer
	RenderPass  uint64
	Framebuffer uint64
	Area        vkRect2D
	ClearCount  uint32
	Clears      unsafe.Pointer
}

type vkViewport struct {
	_                    structs.HostLayout
	X, Y, W, H, Min, Max float32
}

type vkFenceCreateInfo struct {
	_     structs.HostLayout
	SType uint32
	Next  unsafe.Pointer
	Flags uint32
}

type vkSubmitInfo struct {
	_            structs.HostLayout
	SType        uint32
	Next         unsafe.Pointer
	WaitCount    uint32
	Waits        unsafe.Pointer
	WaitStages   unsafe.Pointer
	CommandCount uint32
	Commands     unsafe.Pointer
	SignalCount  uint32
	Signals      unsafe.Pointer
}

type vkPresentInfo struct {
	_              structs.HostLayout
	SType          uint32
	Next           unsafe.Pointer
	WaitCount      uint32
	Waits          unsafe.Pointer
	SwapchainCount uint32
	Swapchains     unsafe.Pointer
	Indices        unsafe.Pointer
	Results        unsafe.Pointer
}

// vkFuncs are the functions, by their names without vk. Those of
// extensions that may be missing are nil then.
type vkFuncs struct {
	EnumerateInstanceExtensionProperties func(layer uintptr, n *uint32, props unsafe.Pointer) int32
	CreateInstance                       func(info unsafe.Pointer, alloc uintptr, inst *uintptr) int32

	DestroyInstance                         func(inst, alloc uintptr)
	EnumeratePhysicalDevices                func(inst uintptr, n *uint32, devs *uintptr) int32
	GetPhysicalDeviceProperties             func(pd uintptr, props unsafe.Pointer)
	GetPhysicalDeviceProperties2            func(pd uintptr, props unsafe.Pointer)
	GetPhysicalDeviceQueueFamilyProperties  func(pd uintptr, n *uint32, props unsafe.Pointer)
	GetPhysicalDeviceMemoryProperties       func(pd uintptr, props unsafe.Pointer)
	EnumerateDeviceExtensionProperties      func(pd, layer uintptr, n *uint32, props unsafe.Pointer) int32
	CreateDevice                            func(pd uintptr, info unsafe.Pointer, alloc uintptr, dev *uintptr) int32
	CreateXcbSurfaceKHR                     func(inst uintptr, info unsafe.Pointer, alloc uintptr, s *uint64) int32
	DestroySurfaceKHR                       func(inst uintptr, s uint64, alloc uintptr)
	GetPhysicalDeviceSurfaceSupportKHR      func(pd uintptr, family uint32, s uint64, ok *uint32) int32
	GetPhysicalDeviceSurfaceCapabilitiesKHR func(pd uintptr, s uint64, caps unsafe.Pointer) int32
	GetPhysicalDeviceSurfaceFormatsKHR      func(pd uintptr, s uint64, n *uint32, f unsafe.Pointer) int32

	DestroyDevice                     func(dev, alloc uintptr)
	DeviceWaitIdle                    func(dev uintptr) int32
	GetDeviceQueue                    func(dev uintptr, family, index uint32, q *uintptr)
	CreateSwapchainKHR                func(dev uintptr, info unsafe.Pointer, alloc uintptr, sc *uint64) int32
	DestroySwapchainKHR               func(dev uintptr, sc uint64, alloc uintptr)
	GetSwapchainImagesKHR             func(dev uintptr, sc uint64, n *uint32, imgs *uint64) int32
	AcquireNextImageKHR               func(dev uintptr, sc, timeout, sem, fence uint64, idx *uint32) int32
	QueuePresentKHR                   func(q uintptr, info unsafe.Pointer) int32
	CreateImageView                   func(dev uintptr, info unsafe.Pointer, alloc uintptr, v *uint64) int32
	DestroyImageView                  func(dev uintptr, v uint64, alloc uintptr)
	CreateRenderPass                  func(dev uintptr, info unsafe.Pointer, alloc uintptr, rp *uint64) int32
	DestroyRenderPass                 func(dev uintptr, rp uint64, alloc uintptr)
	CreateFramebuffer                 func(dev uintptr, info unsafe.Pointer, alloc uintptr, fb *uint64) int32
	DestroyFramebuffer                func(dev uintptr, fb uint64, alloc uintptr)
	CreateShaderModule                func(dev uintptr, info unsafe.Pointer, alloc uintptr, m *uint64) int32
	DestroyShaderModule               func(dev uintptr, m uint64, alloc uintptr)
	CreatePipelineLayout              func(dev uintptr, info unsafe.Pointer, alloc uintptr, l *uint64) int32
	DestroyPipelineLayout             func(dev uintptr, l uint64, alloc uintptr)
	CreateGraphicsPipelines           func(dev uintptr, cache uint64, n uint32, info unsafe.Pointer, alloc uintptr, p *uint64) int32
	DestroyPipeline                   func(dev uintptr, p uint64, alloc uintptr)
	CreateDescriptorSetLayout         func(dev uintptr, info unsafe.Pointer, alloc uintptr, l *uint64) int32
	DestroyDescriptorSetLayout        func(dev uintptr, l uint64, alloc uintptr)
	CreateDescriptorPool              func(dev uintptr, info unsafe.Pointer, alloc uintptr, p *uint64) int32
	DestroyDescriptorPool             func(dev uintptr, p uint64, alloc uintptr)
	AllocateDescriptorSets            func(dev uintptr, info unsafe.Pointer, sets *uint64) int32
	UpdateDescriptorSets              func(dev uintptr, n uint32, writes unsafe.Pointer, copies uint32, c unsafe.Pointer)
	CreateSampler                     func(dev uintptr, info unsafe.Pointer, alloc uintptr, s *uint64) int32
	DestroySampler                    func(dev uintptr, s uint64, alloc uintptr)
	CreateImage                       func(dev uintptr, info unsafe.Pointer, alloc uintptr, img *uint64) int32
	DestroyImage                      func(dev uintptr, img uint64, alloc uintptr)
	GetImageMemoryRequirements        func(dev uintptr, img uint64, req unsafe.Pointer)
	BindImageMemory                   func(dev uintptr, img, mem, off uint64) int32
	CreateBuffer                      func(dev uintptr, info unsafe.Pointer, alloc uintptr, b *uint64) int32
	DestroyBuffer                     func(dev uintptr, b uint64, alloc uintptr)
	GetBufferMemoryRequirements       func(dev uintptr, b uint64, req unsafe.Pointer)
	BindBufferMemory                  func(dev uintptr, b, mem, off uint64) int32
	AllocateMemory                    func(dev uintptr, info unsafe.Pointer, alloc uintptr, mem *uint64) int32
	FreeMemory                        func(dev uintptr, mem uint64, alloc uintptr)
	MapMemory                         func(dev uintptr, mem, off, size uint64, flags uint32, p *uintptr) int32
	GetMemoryHostPointerPropertiesEXT func(dev uintptr, handle uint32, host uintptr, props unsafe.Pointer) int32
	GetMemoryFdPropertiesKHR          func(dev uintptr, handle uint32, fd int32, props unsafe.Pointer) int32
	CreateCommandPool                 func(dev uintptr, info unsafe.Pointer, alloc uintptr, p *uint64) int32
	DestroyCommandPool                func(dev uintptr, p uint64, alloc uintptr)
	AllocateCommandBuffers            func(dev uintptr, info unsafe.Pointer, cmds *uintptr) int32
	BeginCommandBuffer                func(cmd uintptr, info unsafe.Pointer) int32
	EndCommandBuffer                  func(cmd uintptr) int32
	CmdPipelineBarrier                func(cmd uintptr, src, dst, flags, nMem uint32, mem unsafe.Pointer, nBuf uint32, buf unsafe.Pointer, nImg uint32, img unsafe.Pointer)
	CmdCopyBufferToImage              func(cmd uintptr, buf, img uint64, layout, n uint32, regions unsafe.Pointer)
	CmdBeginRenderPass                func(cmd uintptr, info unsafe.Pointer, contents uint32)
	CmdEndRenderPass                  func(cmd uintptr)
	CmdBindPipeline                   func(cmd uintptr, point uint32, p uint64)
	CmdBindDescriptorSets             func(cmd uintptr, point uint32, layout uint64, first, n uint32, sets *uint64, nDyn uint32, dyn unsafe.Pointer)
	CmdPushConstants                  func(cmd uintptr, layout uint64, stages, off, size uint32, values unsafe.Pointer)
	CmdSetViewport                    func(cmd uintptr, first, n uint32, vp unsafe.Pointer)
	CmdSetScissor                     func(cmd uintptr, first, n uint32, r unsafe.Pointer)
	CmdDraw                           func(cmd uintptr, vertices, instances, firstVertex, firstInstance uint32)
	CreateFence                       func(dev uintptr, info unsafe.Pointer, alloc uintptr, f *uint64) int32
	DestroyFence                      func(dev uintptr, f uint64, alloc uintptr)
	WaitForFences                     func(dev uintptr, n uint32, f *uint64, all uint32, timeout uint64) int32
	ResetFences                       func(dev uintptr, n uint32, f *uint64) int32
	CreateSemaphore                   func(dev uintptr, info unsafe.Pointer, alloc uintptr, s *uint64) int32
	DestroySemaphore                  func(dev uintptr, s uint64, alloc uintptr)
	QueueSubmit                       func(q uintptr, n uint32, info unsafe.Pointer, fence uint64) int32
}

// load sets the functions that get finds; the instance's first two are
// found before there is an instance.
func (f *vkFuncs) load(get func(name string) uintptr, global bool) error {
	v := reflect.ValueOf(f).Elem()
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		isGlobal := name == "EnumerateInstanceExtensionProperties" || name == "CreateInstance"
		if isGlobal != global {
			continue
		}
		p := get("vk" + name)
		if p == 0 {
			if name == "GetMemoryHostPointerPropertiesEXT" || name == "GetPhysicalDeviceProperties2" || name == "GetMemoryFdPropertiesKHR" {
				continue
			}
			return fmt.Errorf("vk%s is missing", name)
		}
		purego.RegisterFunc(v.Field(i).Addr().Interface(), p)
	}
	return nil
}

// cstr is s as a C string, in Go's memory.
func cstr(s string) unsafe.Pointer {
	b := append([]byte(s), 0)
	return unsafe.Pointer(&b[0])
}

func cstrs(l []string) unsafe.Pointer {
	if len(l) == 0 {
		return nil
	}
	p := make([]unsafe.Pointer, len(l))
	for i, s := range l {
		p[i] = cstr(s)
	}
	return unsafe.Pointer(&p[0])
}

// cname is a name in a fixed array of C (extension and device names).
func cname(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

type vkError struct {
	what string
	code int32
}

func (e vkError) Error() string { return fmt.Sprintf("vulkan: %s: %d", e.what, e.code) }

func check(what string, ret int32) error {
	if ret != vkSuccess {
		return vkError{what, ret}
	}
	return nil
}

// texture is an image that a quad samples.
type texture struct {
	img, mem, view uint64
	w, h           uint32
	format         uint32
	set            uint64 // its descriptor set
	layout         uint32
}

// hostBuf is a buffer that copies come from: a frame's buffer imported, or
// a staging buffer of the viewer's (host is where it is mapped).
type hostBuf struct {
	buf, mem uint64
	size     uint64
	host     uintptr
}

type swapchain struct {
	handle uint64
	w, h   uint32
	images []uint64
	views  []uint64
	fbs    []uint64
	done   []uint64 // semaphores: the image is drawn
}

// renderer draws the viewer's window.
type renderer struct {
	f      vkFuncs
	inst   uintptr
	pd     uintptr
	dev    uintptr
	queue  uintptr
	family uint32
	surf   uint64
	name   string // the device's

	memTypes     []uint32 // property flags
	hostImport   bool
	dmabufImport bool // VK_EXT_external_memory_dma_buf
	hostAlign    uint64

	format, colorSpace uint32 // the swapchain's
	transform, alpha   uint32
	texFormat          uint32 // the textures' (sRGB if the swapchain is)

	rp, pipe, layout, setLayout, pool, sampler, cmdPool uint64
	cmd                                                 uintptr
	fence, acquired                                     uint64

	sc       swapchain
	stale    bool // the swapchain must be made again
	scr, ui  texture
	staging  hostBuf // the frames' copies when they are not imported
	uiStage  hostBuf
	uiWidth  uint32
	uiHeight uint32
}

// upload is a frame to copy into the screen's texture: rows of rowLength
// pixels from offset in buf.
type upload struct {
	buf       *hostBuf
	offset    uint64
	rowLength uint32
	w, h      uint32
}

// quad is where a texture goes in the window, in clip space (-1 to 1, y
// down), with the point of the texture at each corner (top left, top
// right, bottom left, bottom right).
type quad struct {
	rect  [4]float32
	uv    [8]float32
	flags [4]float32
}

func newRenderer(xconn uintptr, window uint32) (*renderer, error) {
	lib, err := purego.Dlopen(vulkanLib, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, fmt.Errorf("no Vulkan loader (%w): install libvulkan1 and a Vulkan driver (mesa-vulkan-drivers)", err)
	}
	gipaSym, err := purego.Dlsym(lib, "vkGetInstanceProcAddr")
	if err != nil {
		return nil, err
	}
	var gipa func(inst uintptr, name string) uintptr
	purego.RegisterFunc(&gipa, gipaSym)
	r := &renderer{}
	if err := r.f.load(func(n string) uintptr { return gipa(0, n) }, true); err != nil {
		return nil, err
	}
	exts := r.instanceExtensions()
	for _, e := range []string{"VK_KHR_surface", "VK_KHR_xcb_surface"} {
		if !exts[e] {
			return nil, fmt.Errorf("vulkan: the loader has no %s", e)
		}
	}
	app := &vkApplicationInfo{SType: stAppInfo, AppName: cstr("bacon"), Engine: cstr("bacon"), APIVersion: vkAPI11}
	info := &vkInstanceCreateInfo{SType: stInstanceInfo, App: unsafe.Pointer(app), ExtCount: 2, Exts: cstrs([]string{"VK_KHR_surface", "VK_KHR_xcb_surface"})}
	if err := check("vkCreateInstance", r.f.CreateInstance(unsafe.Pointer(info), 0, &r.inst)); err != nil {
		return nil, err
	}
	if err := r.f.load(func(n string) uintptr { return gipa(r.inst, n) }, false); err != nil {
		r.f.DestroyInstance(r.inst, 0)
		return nil, err
	}
	if err := r.init(xconn, window); err != nil {
		r.destroy()
		return nil, err
	}
	return r, nil
}

func (r *renderer) instanceExtensions() map[string]bool {
	var n uint32
	r.f.EnumerateInstanceExtensionProperties(0, &n, nil)
	m := map[string]bool{}
	if n == 0 {
		return m
	}
	b := make([]byte, 260*n)
	if r.f.EnumerateInstanceExtensionProperties(0, &n, unsafe.Pointer(&b[0])) < 0 {
		return m
	}
	for i := range n {
		m[cname(b[260*i:260*i+256])] = true
	}
	return m
}

func (r *renderer) deviceExtensions(pd uintptr) map[string]bool {
	var n uint32
	r.f.EnumerateDeviceExtensionProperties(pd, 0, &n, nil)
	m := map[string]bool{}
	if n == 0 {
		return m
	}
	b := make([]byte, 260*n)
	if r.f.EnumerateDeviceExtensionProperties(pd, 0, &n, unsafe.Pointer(&b[0])) < 0 {
		return m
	}
	for i := range n {
		m[cname(b[260*i:260*i+256])] = true
	}
	return m
}

func (r *renderer) init(xconn uintptr, window uint32) error {
	si := &vkXcbSurfaceCreateInfo{SType: stXcbSurface, Conn: xconn, Window: window}
	if err := check("vkCreateXcbSurfaceKHR", r.f.CreateXcbSurfaceKHR(r.inst, unsafe.Pointer(si), 0, &r.surf)); err != nil {
		return err
	}
	if err := r.pickDevice(); err != nil {
		return err
	}
	if err := r.makeDevice(); err != nil {
		return err
	}
	if err := r.chooseFormat(); err != nil {
		return err
	}
	return r.makePipeline()
}

// pickDevice takes the first GPU that can show on the window, in the order
// of the loader (Mesa's device-select layer puts the display's first), or
// else a CPU's (lavapipe).
func (r *renderer) pickDevice() error {
	n := uint32(16)
	devs := make([]uintptr, n)
	if ret := r.f.EnumeratePhysicalDevices(r.inst, &n, &devs[0]); ret != vkSuccess && ret != vkIncomplete {
		return vkError{"vkEnumeratePhysicalDevices", ret}
	}
	var cpu uintptr
	var cpuFamily uint32
	var cpuName string
	for _, pd := range devs[:n] {
		props := make([]byte, 1024)
		r.f.GetPhysicalDeviceProperties(pd, unsafe.Pointer(&props[0]))
		api, typ := le.Uint32(props[0:]), le.Uint32(props[16:])
		name := cname(props[20 : 20+256])
		if api < vkAPI11 || !r.deviceExtensions(pd)["VK_KHR_swapchain"] {
			continue
		}
		family, ok := r.presentFamily(pd)
		if !ok {
			continue
		}
		if typ == deviceCPU {
			if cpu == 0 {
				cpu, cpuFamily, cpuName = pd, family, name
			}
			continue
		}
		r.pd, r.family, r.name = pd, family, name
		return nil
	}
	if cpu != 0 {
		r.pd, r.family, r.name = cpu, cpuFamily, cpuName
		return nil
	}
	return errors.New("vulkan: no device can show on the window")
}

func (r *renderer) presentFamily(pd uintptr) (uint32, bool) {
	var n uint32
	r.f.GetPhysicalDeviceQueueFamilyProperties(pd, &n, nil)
	if n == 0 {
		return 0, false
	}
	b := make([]byte, 24*n)
	r.f.GetPhysicalDeviceQueueFamilyProperties(pd, &n, unsafe.Pointer(&b[0]))
	for i := range n {
		if le.Uint32(b[24*i:])&queueGraphics == 0 {
			continue
		}
		var ok uint32
		if r.f.GetPhysicalDeviceSurfaceSupportKHR(pd, i, r.surf, &ok) == vkSuccess && ok != 0 {
			return i, true
		}
	}
	return 0, false
}

func (r *renderer) makeDevice() error {
	mp := make([]byte, 520)
	r.f.GetPhysicalDeviceMemoryProperties(r.pd, unsafe.Pointer(&mp[0]))
	for i := range min(le.Uint32(mp), 32) {
		r.memTypes = append(r.memTypes, le.Uint32(mp[4+8*i:]))
	}
	exts := []string{"VK_KHR_swapchain"}
	if r.deviceExtensions(r.pd)["VK_EXT_external_memory_host"] && r.f.GetPhysicalDeviceProperties2 != nil {
		// VkPhysicalDeviceExternalMemoryHostPropertiesEXT in the chain of
		// VkPhysicalDeviceProperties2.
		host := make([]uint64, 3) // sType, pNext, minImportedHostPointerAlignment
		host[0] = stExternalMemHostProps
		props := make([]uint64, 128)
		props[0] = stProperties2
		props[1] = uint64(uintptr(unsafe.Pointer(&host[0])))
		r.f.GetPhysicalDeviceProperties2(r.pd, unsafe.Pointer(&props[0]))
		if a := host[2]; a > 0 && a <= 1<<16 && a&(a-1) == 0 {
			r.hostImport, r.hostAlign = true, a
			exts = append(exts, "VK_EXT_external_memory_host")
		}
	}
	if de := r.deviceExtensions(r.pd); de["VK_KHR_external_memory_fd"] && de["VK_EXT_external_memory_dma_buf"] {
		r.dmabufImport = true
		exts = append(exts, "VK_KHR_external_memory_fd", "VK_EXT_external_memory_dma_buf")
	}
	prio := []float32{1}
	q := &vkDeviceQueueCreateInfo{SType: stQueueInfo, Family: r.family, Count: 1, Priorities: unsafe.Pointer(&prio[0])}
	info := &vkDeviceCreateInfo{SType: stDeviceInfo, QueueCount: 1, Queues: unsafe.Pointer(q), ExtCount: uint32(len(exts)), Exts: cstrs(exts)}
	if err := check("vkCreateDevice", r.f.CreateDevice(r.pd, unsafe.Pointer(info), 0, &r.dev)); err != nil {
		return err
	}
	r.f.GetDeviceQueue(r.dev, r.family, 0, &r.queue)
	cp := &vkCommandPoolCreateInfo{SType: stCommandPool, Flags: poolResetCommand, Family: r.family}
	if err := check("vkCreateCommandPool", r.f.CreateCommandPool(r.dev, unsafe.Pointer(cp), 0, &r.cmdPool)); err != nil {
		return err
	}
	ca := &vkCommandBufferAllocateInfo{SType: stCommandAlloc, Pool: r.cmdPool, Count: 1}
	if err := check("vkAllocateCommandBuffers", r.f.AllocateCommandBuffers(r.dev, unsafe.Pointer(ca), &r.cmd)); err != nil {
		return err
	}
	fi := &vkFenceCreateInfo{SType: stFence, Flags: fenceSignaled}
	if err := check("vkCreateFence", r.f.CreateFence(r.dev, unsafe.Pointer(fi), 0, &r.fence)); err != nil {
		return err
	}
	return r.semaphore(&r.acquired)
}

func (r *renderer) semaphore(s *uint64) error {
	si := &vkFenceCreateInfo{SType: stSemaphore}
	return check("vkCreateSemaphore", r.f.CreateSemaphore(r.dev, unsafe.Pointer(si), 0, s))
}

// chooseFormat takes an 8-bit BGRA or RGBA format for the swapchain, one
// that does not convert to sRGB if there is one.
func (r *renderer) chooseFormat() error {
	var n uint32
	r.f.GetPhysicalDeviceSurfaceFormatsKHR(r.pd, r.surf, &n, nil)
	if n == 0 {
		return errors.New("vulkan: the window has no formats")
	}
	fs := make([]vkSurfaceFormat, n)
	r.f.GetPhysicalDeviceSurfaceFormatsKHR(r.pd, r.surf, &n, unsafe.Pointer(&fs[0]))
	best := -1
	rank := func(f uint32) int {
		switch f {
		case fmtB8G8R8A8Unorm, fmtR8G8B8A8Unorm:
			return 2
		case fmtB8G8R8A8SRGB, fmtR8G8B8A8SRGB:
			return 1
		}
		return 0
	}
	for i, f := range fs[:n] {
		if f.ColorSpace == 0 && (best < 0 || rank(f.Format) > rank(fs[best].Format)) {
			best = i
		}
	}
	if best < 0 || rank(fs[best].Format) == 0 {
		return errors.New("vulkan: the window has no 8-bit RGB format")
	}
	r.format, r.colorSpace = fs[best].Format, fs[best].ColorSpace
	r.texFormat = fmtR8G8B8A8Unorm
	if rank(r.format) == 1 {
		// The textures' pixels are sRGB already: sampled as such, they
		// are written back as they were.
		r.texFormat = fmtR8G8B8A8SRGB
	}
	return nil
}

func (r *renderer) makePipeline() error {
	att := &vkAttachmentDescription{Format: r.format, Samples: 1, Load: 1 /* clear */, Store: 0, SLoad: 2, SStore: 1, I: layoutUndefined, F: layoutPresent}
	ref := &vkAttachmentReference{Attachment: 0, Layout: layoutColor}
	sub := &vkSubpassDescription{ColorCount: 1, Colors: unsafe.Pointer(ref)}
	dep := &vkSubpassDependency{Src: vkSubpassExtern, Dst: 0, SrcStage: stageColorOutput, DstStage: stageColorOutput, DstAccess: accessColorWrite}
	rpi := &vkRenderPassCreateInfo{SType: stRenderPass, AttachmentCount: 1, Attachments: unsafe.Pointer(att), SubpassCount: 1, Subpasses: unsafe.Pointer(sub), DepCount: 1, Deps: unsafe.Pointer(dep)}
	if err := check("vkCreateRenderPass", r.f.CreateRenderPass(r.dev, unsafe.Pointer(rpi), 0, &r.rp)); err != nil {
		return err
	}
	bind := &vkSetLayoutBinding{Binding: 0, Type: descCombined, Count: 1, Stages: shaderFragment}
	sli := &vkSetLayoutCreateInfo{SType: stSetLayout, Count: 1, Bindings: unsafe.Pointer(bind)}
	if err := check("vkCreateDescriptorSetLayout", r.f.CreateDescriptorSetLayout(r.dev, unsafe.Pointer(sli), 0, &r.setLayout)); err != nil {
		return err
	}
	push := &vkPushConstantRange{Stages: shaderVertex | shaderFragment, Size: uint32(unsafe.Sizeof(quad{}))}
	sets := []uint64{r.setLayout}
	pli := &vkPipelineLayoutCreateInfo{SType: stPipelineLayout, SetCount: 1, Sets: unsafe.Pointer(&sets[0]), PushCount: 1, PushRanges: unsafe.Pointer(push)}
	if err := check("vkCreatePipelineLayout", r.f.CreatePipelineLayout(r.dev, unsafe.Pointer(pli), 0, &r.layout)); err != nil {
		return err
	}
	module := func(code []byte) (uint64, error) {
		words := make([]uint32, len(code)/4) // aligned for the driver
		for i := range words {
			words[i] = le.Uint32(code[4*i:])
		}
		mi := &vkShaderModuleCreateInfo{SType: stShaderModule, Size: uintptr(len(code)), Code: unsafe.Pointer(&words[0])}
		var m uint64
		return m, check("vkCreateShaderModule", r.f.CreateShaderModule(r.dev, unsafe.Pointer(mi), 0, &m))
	}
	vs, err := module(vertSPV)
	if err != nil {
		return err
	}
	defer r.f.DestroyShaderModule(r.dev, vs, 0)
	fs, err := module(fragSPV)
	if err != nil {
		return err
	}
	defer r.f.DestroyShaderModule(r.dev, fs, 0)
	main := cstr("main")
	stages := []vkShaderStage{
		{SType: stShaderStage, Stage: shaderVertex, Module: vs, Name: main},
		{SType: stShaderStage, Stage: shaderFragment, Module: fs, Name: main},
	}
	vi := &vkVertexInputState{SType: stVertexInput}
	ia := &vkInputAssemblyState{SType: stInputAssembly, Topology: 4} // triangle strip
	vp := &vkViewportState{SType: stViewportState, ViewportCount: 1, ScissorCount: 1}
	rs := &vkRasterizationState{SType: stRasterization, LineWidth: 1}
	ms := &vkMultisampleState{SType: stMultisample, Samples: 1}
	// Premultiplied alpha: the screen's quad is opaque.
	blend := &vkColorBlendAttachment{Enable: 1, SrcColor: 1, DstColor: 7, SrcA: 1, DstA: 7, WriteMask: 0xf}
	cb := &vkColorBlendState{SType: stColorBlend, AttachmentCount: 1, Attachments: unsafe.Pointer(blend)}
	dyn := []uint32{0, 1} // viewport, scissor
	ds := &vkDynamicState{SType: stDynamicState, Count: 2, States: unsafe.Pointer(&dyn[0])}
	gpi := &vkGraphicsPipelineCreateInfo{SType: stGraphicsPipeline, StageCount: 2, Stages: unsafe.Pointer(&stages[0]),
		VertexInput: unsafe.Pointer(vi), InputAssembly: unsafe.Pointer(ia), Viewport: unsafe.Pointer(vp), Raster: unsafe.Pointer(rs),
		Multisample: unsafe.Pointer(ms), ColorBlend: unsafe.Pointer(cb), Dynamic: unsafe.Pointer(ds), Layout: r.layout, RenderPass: r.rp, BaseIndex: -1}
	if err := check("vkCreateGraphicsPipelines", r.f.CreateGraphicsPipelines(r.dev, 0, 1, unsafe.Pointer(gpi), 0, &r.pipe)); err != nil {
		return err
	}
	smp := &vkSamplerCreateInfo{SType: stSampler, Mag: 1, Min: 1, U: 2, V: 2, W: 2, MaxAnisotropy: 1, MaxLod: 0.25} // linear, clamp to edge
	if err := check("vkCreateSampler", r.f.CreateSampler(r.dev, unsafe.Pointer(smp), 0, &r.sampler)); err != nil {
		return err
	}
	size := &vkPoolSize{Type: descCombined, Count: 2}
	dpi := &vkDescriptorPoolCreateInfo{SType: stDescriptorPool, MaxSets: 2, SizeCount: 1, Sizes: unsafe.Pointer(size)}
	if err := check("vkCreateDescriptorPool", r.f.CreateDescriptorPool(r.dev, unsafe.Pointer(dpi), 0, &r.pool)); err != nil {
		return err
	}
	layouts := []uint64{r.setLayout, r.setLayout}
	out := make([]uint64, 2)
	sai := &vkSetAllocateInfo{SType: stSetAlloc, Pool: r.pool, Count: 2, Layouts: unsafe.Pointer(&layouts[0])}
	if err := check("vkAllocateDescriptorSets", r.f.AllocateDescriptorSets(r.dev, unsafe.Pointer(sai), &out[0])); err != nil {
		return err
	}
	r.scr.set, r.ui.set = out[0], out[1]
	return nil
}

// memType is a memory type of bits with the flags, -1 if none.
func (r *renderer) memType(bits, want uint32) int {
	for i, f := range r.memTypes {
		if bits&(1<<i) != 0 && f&want == want {
			return i
		}
	}
	return -1
}

// makeSwapchain makes the swapchain for a window of w x h, which it may
// not be if the window server says otherwise. It reports false if there
// is nothing to draw on (a window of no size).
func (r *renderer) makeSwapchain(w, h uint32) (bool, error) {
	var caps vkSurfaceCapabilities
	if err := check("vkGetPhysicalDeviceSurfaceCapabilitiesKHR", r.f.GetPhysicalDeviceSurfaceCapabilitiesKHR(r.pd, r.surf, unsafe.Pointer(&caps))); err != nil {
		return false, err
	}
	ext := caps.Current
	if ext.W == extentUndefined {
		ext = vkExtent2D{W: min(max(w, caps.MinSize.W), caps.MaxSize.W), H: min(max(h, caps.MinSize.H), caps.MaxSize.H)}
	}
	if ext.W == 0 || ext.H == 0 {
		return false, nil
	}
	images := caps.MinImages + 1
	if caps.MaxImages > 0 {
		images = min(images, caps.MaxImages)
	}
	alpha := uint32(alphaOpaque)
	if caps.CompositeAlpha&alphaOpaque == 0 {
		alpha = caps.CompositeAlpha & -caps.CompositeAlpha // the lowest
	}
	r.f.DeviceWaitIdle(r.dev)
	old := r.sc
	info := &vkSwapchainCreateInfo{SType: stSwapchain, Surface: r.surf, MinImages: images, Format: r.format, ColorSpace: r.colorSpace,
		Extent: ext, Layers: 1, Usage: usageColor, Transform: caps.Transform, CompositeAlpha: alpha, PresentMode: presentFIFO, Clipped: 1, Old: old.handle}
	var sc swapchain
	ret := r.f.CreateSwapchainKHR(r.dev, unsafe.Pointer(info), 0, &sc.handle)
	r.destroySwapchain(&old)
	r.sc = swapchain{}
	if err := check("vkCreateSwapchainKHR", ret); err != nil {
		return false, err
	}
	sc.w, sc.h = ext.W, ext.H
	var n uint32
	r.f.GetSwapchainImagesKHR(r.dev, sc.handle, &n, nil)
	sc.images = make([]uint64, n)
	if err := check("vkGetSwapchainImagesKHR", r.f.GetSwapchainImagesKHR(r.dev, sc.handle, &n, &sc.images[0])); err != nil {
		r.destroySwapchain(&sc)
		return false, err
	}
	for _, img := range sc.images[:n] {
		v, err := r.imageView(img, r.format)
		if err != nil {
			r.destroySwapchain(&sc)
			return false, err
		}
		sc.views = append(sc.views, v)
		views := []uint64{v}
		fi := &vkFramebufferCreateInfo{SType: stFramebuffer, RenderPass: r.rp, AttachmentCount: 1, Attachments: unsafe.Pointer(&views[0]), W: ext.W, H: ext.H, Layers: 1}
		var fb uint64
		if err := check("vkCreateFramebuffer", r.f.CreateFramebuffer(r.dev, unsafe.Pointer(fi), 0, &fb)); err != nil {
			r.destroySwapchain(&sc)
			return false, err
		}
		sc.fbs = append(sc.fbs, fb)
		var s uint64
		if err := r.semaphore(&s); err != nil {
			r.destroySwapchain(&sc)
			return false, err
		}
		sc.done = append(sc.done, s)
	}
	r.sc, r.stale = sc, false
	return true, nil
}

func (r *renderer) destroySwapchain(sc *swapchain) {
	for _, s := range sc.done {
		r.f.DestroySemaphore(r.dev, s, 0)
	}
	for _, fb := range sc.fbs {
		r.f.DestroyFramebuffer(r.dev, fb, 0)
	}
	for _, v := range sc.views {
		r.f.DestroyImageView(r.dev, v, 0)
	}
	if sc.handle != 0 {
		r.f.DestroySwapchainKHR(r.dev, sc.handle, 0)
	}
	*sc = swapchain{}
}

func (r *renderer) imageView(img uint64, format uint32) (uint64, error) {
	vi := &vkImageViewCreateInfo{SType: stImageView, Image: img, ViewType: 1, Format: format, Range: colorRange}
	var v uint64
	return v, check("vkCreateImageView", r.f.CreateImageView(r.dev, unsafe.Pointer(vi), 0, &v))
}

// sizeTexture makes t an image of w x h (its contents undefined) if it is
// not one already.
func (r *renderer) sizeTexture(t *texture, w, h uint32) error {
	if t.img != 0 && t.w == w && t.h == h && t.format == r.texFormat {
		return nil
	}
	r.freeTexture(t)
	ii := &vkImageCreateInfo{SType: stImage, ImageType: 1, Format: r.texFormat, W: w, H: h, D: 1, Mips: 1, Layers: 1, Samples: 1,
		Usage: usageTransferDst | usageSampled, InitialLayout: layoutUndefined}
	if err := check("vkCreateImage", r.f.CreateImage(r.dev, unsafe.Pointer(ii), 0, &t.img)); err != nil {
		return err
	}
	var req vkMemoryRequirements
	r.f.GetImageMemoryRequirements(r.dev, t.img, unsafe.Pointer(&req))
	mt := r.memType(req.TypeBits, memDeviceLocal)
	if mt < 0 {
		mt = r.memType(req.TypeBits, 0)
	}
	ai := &vkMemoryAllocateInfo{SType: stMemAlloc, Size: req.Size, Type: uint32(mt)}
	if err := check("vkAllocateMemory", r.f.AllocateMemory(r.dev, unsafe.Pointer(ai), 0, &t.mem)); err != nil {
		r.freeTexture(t)
		return err
	}
	if err := check("vkBindImageMemory", r.f.BindImageMemory(r.dev, t.img, t.mem, 0)); err != nil {
		r.freeTexture(t)
		return err
	}
	v, err := r.imageView(t.img, r.texFormat)
	if err != nil {
		r.freeTexture(t)
		return err
	}
	t.view, t.w, t.h, t.format, t.layout = v, w, h, r.texFormat, layoutUndefined
	img := &vkDescriptorImageInfo{Sampler: r.sampler, View: t.view, Layout: layoutShaderRead}
	wr := &vkWriteDescriptorSet{SType: stWriteSet, Set: t.set, Count: 1, Type: descCombined, Images: unsafe.Pointer(img)}
	r.f.UpdateDescriptorSets(r.dev, 1, unsafe.Pointer(wr), 0, nil)
	return nil
}

func (r *renderer) freeTexture(t *texture) {
	if t.view != 0 {
		r.f.DestroyImageView(r.dev, t.view, 0)
	}
	if t.img != 0 {
		r.f.DestroyImage(r.dev, t.img, 0)
	}
	if t.mem != 0 {
		r.f.FreeMemory(r.dev, t.mem, 0)
	}
	t.img, t.mem, t.view, t.w, t.h = 0, 0, 0, 0, 0
}

// importBuffer makes a buffer of the memory at host (a frame's buffer, as
// the viewer maps it), nil if the driver cannot.
func (r *renderer) importBuffer(host uintptr, size uint64) *hostBuf {
	if !r.hostImport || r.f.GetMemoryHostPointerPropertiesEXT == nil || uint64(host)%r.hostAlign != 0 || size%r.hostAlign != 0 || size == 0 {
		return nil
	}
	props := &vkHostPointerProperties{SType: stHostPointerProps}
	if r.f.GetMemoryHostPointerPropertiesEXT(r.dev, handleHostAlloc, host, unsafe.Pointer(props)) != vkSuccess {
		return nil
	}
	ext := &vkExternalBufferCreateInfo{SType: stExternalBuffer, HandleTypes: handleHostAlloc}
	bi := &vkBufferCreateInfo{SType: stBuffer, Next: unsafe.Pointer(ext), Size: size, Usage: usageTransferSrc}
	b := &hostBuf{size: size, host: host}
	if r.f.CreateBuffer(r.dev, unsafe.Pointer(bi), 0, &b.buf) != vkSuccess {
		return nil
	}
	var req vkMemoryRequirements
	r.f.GetBufferMemoryRequirements(r.dev, b.buf, unsafe.Pointer(&req))
	mt := r.memType(req.TypeBits&props.TypeBits, 0)
	if mt < 0 || req.Size > size {
		r.freeBuffer(b)
		return nil
	}
	imp := &vkImportHostPointerInfo{SType: stImportHostPointer, HandleType: handleHostAlloc, Host: host}
	ai := &vkMemoryAllocateInfo{SType: stMemAlloc, Next: unsafe.Pointer(imp), Size: size, Type: uint32(mt)}
	if r.f.AllocateMemory(r.dev, unsafe.Pointer(ai), 0, &b.mem) != vkSuccess || r.f.BindBufferMemory(r.dev, b.buf, b.mem, 0) != vkSuccess {
		r.freeBuffer(b)
		return nil
	}
	return b
}

// importDmabuf makes a buffer of the dma-buf fd of size bytes (a frame's
// buffer that is the GPU's: those of containers with the GPU on Linux), nil
// if the driver cannot. The GPU reads it in place: AMD's imports no shared
// memory of the host, but takes dma-bufs. fd stays the caller's.
func (r *renderer) importDmabuf(fd int, size uint64) *hostBuf {
	if !r.dmabufImport || r.f.GetMemoryFdPropertiesKHR == nil || size == 0 {
		return nil
	}
	props := &vkHostPointerProperties{SType: stMemoryFdProps}
	if r.f.GetMemoryFdPropertiesKHR(r.dev, handleDmabuf, int32(fd), unsafe.Pointer(props)) != vkSuccess {
		return nil
	}
	ext := &vkExternalBufferCreateInfo{SType: stExternalBuffer, HandleTypes: handleDmabuf}
	bi := &vkBufferCreateInfo{SType: stBuffer, Next: unsafe.Pointer(ext), Size: size, Usage: usageTransferSrc}
	b := &hostBuf{size: size}
	if r.f.CreateBuffer(r.dev, unsafe.Pointer(bi), 0, &b.buf) != vkSuccess {
		return nil
	}
	var req vkMemoryRequirements
	r.f.GetBufferMemoryRequirements(r.dev, b.buf, unsafe.Pointer(&req))
	mt := r.memType(req.TypeBits&props.TypeBits, 0)
	if mt < 0 || req.Size > size {
		r.freeBuffer(b)
		return nil
	}
	dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		r.freeBuffer(b)
		return nil
	}
	imp := &vkImportMemoryFdInfo{SType: stImportMemoryFd, HandleType: handleDmabuf, FD: int32(dup)}
	ai := &vkMemoryAllocateInfo{SType: stMemAlloc, Next: unsafe.Pointer(imp), Size: size, Type: uint32(mt)}
	if r.f.AllocateMemory(r.dev, unsafe.Pointer(ai), 0, &b.mem) != vkSuccess {
		unix.Close(dup) // the driver takes it only when it succeeds
		r.freeBuffer(b)
		return nil
	}
	if r.f.BindBufferMemory(r.dev, b.buf, b.mem, 0) != vkSuccess {
		r.freeBuffer(b)
		return nil
	}
	return b
}

// staged makes b a mapped buffer of the host of at least size bytes.
func (r *renderer) staged(b *hostBuf, size uint64) error {
	if b.buf != 0 && b.size >= size {
		return nil
	}
	r.freeBuffer(b)
	size = (size + 0xffff) &^ 0xffff
	bi := &vkBufferCreateInfo{SType: stBuffer, Size: size, Usage: usageTransferSrc}
	if err := check("vkCreateBuffer", r.f.CreateBuffer(r.dev, unsafe.Pointer(bi), 0, &b.buf)); err != nil {
		return err
	}
	var req vkMemoryRequirements
	r.f.GetBufferMemoryRequirements(r.dev, b.buf, unsafe.Pointer(&req))
	mt := r.memType(req.TypeBits, memHostVisible|memHostCoherent)
	if mt < 0 {
		r.freeBuffer(b)
		return errors.New("vulkan: no memory that the host sees")
	}
	ai := &vkMemoryAllocateInfo{SType: stMemAlloc, Size: req.Size, Type: uint32(mt)}
	if err := check("vkAllocateMemory", r.f.AllocateMemory(r.dev, unsafe.Pointer(ai), 0, &b.mem)); err != nil {
		r.freeBuffer(b)
		return err
	}
	if err := check("vkBindBufferMemory", r.f.BindBufferMemory(r.dev, b.buf, b.mem, 0)); err != nil {
		r.freeBuffer(b)
		return err
	}
	if err := check("vkMapMemory", r.f.MapMemory(r.dev, b.mem, 0, vkWholeSize, 0, &b.host)); err != nil {
		r.freeBuffer(b)
		return err
	}
	b.size = size
	return nil
}

// freeBuffer frees b (its memory is unmapped with it). The GPU is done
// with it: each draw waits for it.
func (r *renderer) freeBuffer(b *hostBuf) {
	if b.buf != 0 {
		r.f.DestroyBuffer(r.dev, b.buf, 0)
	}
	if b.mem != 0 {
		r.f.FreeMemory(r.dev, b.mem, 0)
	}
	*b = hostBuf{}
}

// stage copies n bytes at src into the staging buffer of frames.
func (r *renderer) stage(src uintptr, n uint64) (*hostBuf, error) {
	if err := r.staged(&r.staging, n); err != nil {
		return nil, err
	}
	copy(unsafe.Slice((*byte)(ptrOf(r.staging.host)), n), unsafe.Slice((*byte)(ptrOf(src)), n))
	return &r.staging, nil
}

// copyIn records the copy of rows of b into t, which is then for sampling.
func (r *renderer) copyIn(t *texture, b *hostBuf, offset uint64, rowLength, w, h uint32) {
	r.barrier(t, layoutTransferDst, stageFragment|stageTop, stageTransfer, accessShaderRead, accessTransferW)
	region := &vkBufferImageCopy{Offset: offset, RowLength: rowLength, Aspect: aspectColor, Layers: 1, W: w, H: h, D: 1}
	r.f.CmdCopyBufferToImage(r.cmd, b.buf, t.img, layoutTransferDst, 1, unsafe.Pointer(region))
	r.barrier(t, layoutShaderRead, stageTransfer, stageFragment, accessTransferW, accessShaderRead)
}

func (r *renderer) barrier(t *texture, to, src, dst, srcAccess, dstAccess uint32) {
	if t.layout == layoutUndefined {
		srcAccess = 0
	}
	b := &vkImageMemoryBarrier{SType: stImageBarrier, SrcAccess: srcAccess, DstAccess: dstAccess, Old: t.layout, New: to,
		SrcFamily: vkQueueIgnored, DstFamily: vkQueueIgnored, Image: t.img, Range: colorRange}
	r.f.CmdPipelineBarrier(r.cmd, src, dst, 0, 0, nil, 0, nil, 1, unsafe.Pointer(b))
	t.layout = to
}

// draw draws the window of w x h: a new frame first if up says so, a new
// picture of the viewer's own if ui is not nil, then the screen's quad and
// the viewer's over it. It returns once the GPU is done with the frame's
// buffer; presented is false when there was nothing to draw on.
func (r *renderer) draw(w, h uint32, up *upload, ui []byte, uiW, uiH uint32, scr *quad, showUI bool) (presented bool, err error) {
	if r.sc.handle == 0 || r.stale || r.sc.w != w || r.sc.h != h {
		ok, err := r.makeSwapchain(w, h)
		if err != nil || !ok {
			return false, err
		}
	}
	var idx uint32
	ret := r.f.AcquireNextImageKHR(r.dev, r.sc.handle, ^uint64(0), r.acquired, 0, &idx)
	if ret == vkErrOutOfDate {
		if ok, err := r.makeSwapchain(w, h); err != nil || !ok {
			return false, err
		}
		ret = r.f.AcquireNextImageKHR(r.dev, r.sc.handle, ^uint64(0), r.acquired, 0, &idx)
	}
	if ret == vkSuboptimal {
		r.stale = true
	} else if err := check("vkAcquireNextImageKHR", ret); err != nil {
		if ret == vkErrOutOfDate {
			r.stale = true
			return false, nil
		}
		return false, err
	}
	if err := check("vkResetFences", r.f.ResetFences(r.dev, 1, &r.fence)); err != nil {
		return false, err
	}
	begin := &vkCommandBufferBeginInfo{SType: stCommandBegin, Flags: beginOneTimeSubmit}
	if err := check("vkBeginCommandBuffer", r.f.BeginCommandBuffer(r.cmd, unsafe.Pointer(begin))); err != nil {
		return false, err
	}
	if up != nil {
		if err := r.sizeTexture(&r.scr, up.w, up.h); err != nil {
			return false, err
		}
		r.copyIn(&r.scr, up.buf, up.offset, up.rowLength, up.w, up.h)
	}
	if ui != nil {
		if err := r.staged(&r.uiStage, uint64(len(ui))); err != nil {
			return false, err
		}
		copy(unsafe.Slice((*byte)(ptrOf(r.uiStage.host)), len(ui)), ui)
		if err := r.sizeTexture(&r.ui, uiW, uiH); err != nil {
			return false, err
		}
		r.copyIn(&r.ui, &r.uiStage, 0, uiW, uiW, uiH)
	}
	clear := [4]float32{0, 0, 0, 1}
	rpb := &vkRenderPassBeginInfo{SType: stRenderPassBegin, RenderPass: r.rp, Framebuffer: r.sc.fbs[idx],
		Area: vkRect2D{Extent: vkExtent2D{W: r.sc.w, H: r.sc.h}}, ClearCount: 1, Clears: unsafe.Pointer(&clear[0])}
	r.f.CmdBeginRenderPass(r.cmd, unsafe.Pointer(rpb), 0)
	vp := &vkViewport{W: float32(r.sc.w), H: float32(r.sc.h), Max: 1}
	r.f.CmdSetViewport(r.cmd, 0, 1, unsafe.Pointer(vp))
	sc := &vkRect2D{Extent: vkExtent2D{W: r.sc.w, H: r.sc.h}}
	r.f.CmdSetScissor(r.cmd, 0, 1, unsafe.Pointer(sc))
	r.f.CmdBindPipeline(r.cmd, 0, r.pipe)
	quadOf := func(t *texture, q *quad) {
		r.f.CmdBindDescriptorSets(r.cmd, 0, r.layout, 0, 1, &t.set, 0, nil)
		r.f.CmdPushConstants(r.cmd, r.layout, shaderVertex|shaderFragment, 0, uint32(unsafe.Sizeof(*q)), unsafe.Pointer(q))
		r.f.CmdDraw(r.cmd, 4, 1, 0, 0)
	}
	if scr != nil && r.scr.layout == layoutShaderRead {
		quadOf(&r.scr, scr)
	}
	if showUI && r.ui.layout == layoutShaderRead {
		// The window's pixels: the picture has the window's size, and
		// may not have the swapchain's for a moment while it changes.
		fw, fh := float32(r.ui.w)/float32(r.sc.w), float32(r.ui.h)/float32(r.sc.h)
		quadOf(&r.ui, &quad{rect: [4]float32{-1, -1, -1 + 2*fw, -1 + 2*fh}, uv: [8]float32{0, 0, 1, 0, 0, 1, 1, 1}})
	}
	r.f.CmdEndRenderPass(r.cmd)
	if err := check("vkEndCommandBuffer", r.f.EndCommandBuffer(r.cmd)); err != nil {
		return false, err
	}
	waitStage := uint32(stageColorOutput)
	cmds := []uintptr{r.cmd}
	si := &vkSubmitInfo{SType: stSubmit, WaitCount: 1, Waits: unsafe.Pointer(&r.acquired), WaitStages: unsafe.Pointer(&waitStage),
		CommandCount: 1, Commands: unsafe.Pointer(&cmds[0]), SignalCount: 1, Signals: unsafe.Pointer(&r.sc.done[idx])}
	if err := check("vkQueueSubmit", r.f.QueueSubmit(r.queue, 1, unsafe.Pointer(si), r.fence)); err != nil {
		return false, err
	}
	if err := check("vkWaitForFences", r.f.WaitForFences(r.dev, 1, &r.fence, 1, ^uint64(0))); err != nil {
		return false, err
	}
	pi := &vkPresentInfo{SType: stPresent, WaitCount: 1, Waits: unsafe.Pointer(&r.sc.done[idx]), SwapchainCount: 1,
		Swapchains: unsafe.Pointer(&r.sc.handle), Indices: unsafe.Pointer(&idx)}
	switch ret := r.f.QueuePresentKHR(r.queue, unsafe.Pointer(pi)); ret {
	case vkSuccess:
	case vkSuboptimal, vkErrOutOfDate:
		r.stale = true
	default:
		return true, vkError{"vkQueuePresentKHR", ret}
	}
	return true, nil
}

func (r *renderer) destroy() {
	if r.dev != 0 {
		r.f.DeviceWaitIdle(r.dev)
		r.destroySwapchain(&r.sc)
		r.freeTexture(&r.scr)
		r.freeTexture(&r.ui)
		r.freeBuffer(&r.staging)
		r.freeBuffer(&r.uiStage)
		for _, x := range []struct {
			h  *uint64
			fn func(uintptr, uint64, uintptr)
		}{
			{&r.pipe, r.f.DestroyPipeline}, {&r.layout, r.f.DestroyPipelineLayout}, {&r.setLayout, r.f.DestroyDescriptorSetLayout},
			{&r.pool, r.f.DestroyDescriptorPool}, {&r.sampler, r.f.DestroySampler}, {&r.rp, r.f.DestroyRenderPass},
			{&r.fence, r.f.DestroyFence}, {&r.acquired, r.f.DestroySemaphore}, {&r.cmdPool, r.f.DestroyCommandPool},
		} {
			if *x.h != 0 {
				x.fn(r.dev, *x.h, 0)
				*x.h = 0
			}
		}
		r.f.DestroyDevice(r.dev, 0)
		r.dev = 0
	}
	if r.surf != 0 {
		r.f.DestroySurfaceKHR(r.inst, r.surf, 0)
		r.surf = 0
	}
	if r.inst != 0 {
		r.f.DestroyInstance(r.inst, 0)
		r.inst = 0
	}
}
