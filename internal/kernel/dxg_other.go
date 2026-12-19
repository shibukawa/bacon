//go:build !windows

package kernel

import (
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/virgl"
)

// /dev/dxg (WSL2's GPU interface) is only provided on Windows. Other hosts
// offer only the virtio-gpu render node for Vulkan (virtgpu.go).

const dxgMinor = 258

// GPUSupported reports whether this host can give containers its GPUs
// (Kernel.GPU).
const GPUSupported = virgl.Supported

// dxgSupported: the GPU is offered as a DRM render node only, not as /dev/dxg.
const dxgSupported = false

// InitGPU prepares the host side of Kernel.GPU: it loads virglrenderer, on
// Linux in a helper process.
func InitGPU() error { return virgl.Init() }

func (k *Kernel) setupGPU(dev, sys *vfs.Inode) { k.setupRenderNode(dev, sys) }

// dxgFile is never opened: dxgSupported is false.
type dxgFile struct{ devNull }

func newDxgFile() *dxgFile { return &dxgFile{} }
