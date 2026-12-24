//go:build !windows

package screen

// gpuMemory is Windows's (gpumem_windows.go).
type gpuMemory struct{}

// NewGPUBuffer makes a buffer that the host's GPU draws into for the guest
// (Venus): shared memory, which the render server imports as host memory.
func NewGPUBuffer(width, height, pitch uint32, size uint64) (*Buffer, error) {
	return NewShmBuffer(width, height, pitch, size)
}

// GPUPitchAlign is the alignment of the rows of the GPU's linear images, which
// the buffers that it draws into must have (MoltenVK: 16 bytes).
const GPUPitchAlign = 16

// GPU is for buffers of Vulkan memory, on Windows: none here.
func (b *Buffer) GPU() (handle uintptr, memType uint32, size uint64, uuid [16]byte, ok bool) {
	return 0, 0, 0, uuid, false
}
