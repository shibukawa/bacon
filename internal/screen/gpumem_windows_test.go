package screen

import (
	"testing"

	"golang.org/x/sys/windows"
)

// TestGPUBuffer allocates a buffer in exportable Vulkan memory, writes it
// through its mapping, and sends its description as the pipe does.
func TestGPUBuffer(t *testing.T) {
	if _, err := gpuAlloc(); err != nil {
		t.Skip("no GPU memory to export:", err)
	}
	const w, h = 922, 16
	pitch := uint32((w*4 + GPUPitchAlign - 1) &^ (GPUPitchAlign - 1))
	b, err := NewGPUBuffer(w, h, pitch, uint64(pitch)*h)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Free()
	if b.Host == 0 || b.Size < uint64(pitch)*h || b.Size%4096 != 0 {
		t.Fatalf("buffer: host %#x size %d", b.Host, b.Size)
	}
	px := pixels(b.Host, int(b.Size/4))
	for i := range px {
		px[i] = uint32(i)
	}
	if px[len(px)-1] != uint32(len(px)-1) {
		t.Fatal("the mapping does not keep what was written")
	}
	handle, memType, size, uuid, ok := b.GPU()
	if !ok || handle == 0 || size != b.Size {
		t.Fatalf("GPU: handle %#x size %d ok %v", handle, size, ok)
	}
	g := parseGPUInfo(gpuInfo(b), windows.Handle(handle))
	if g == nil || g.MemoryType != memType || g.Size != size || g.DeviceUUID != uuid || g.Handle != handle {
		t.Fatalf("parseGPUInfo: %+v, want type %d size %d", g, memType, size)
	}
}
