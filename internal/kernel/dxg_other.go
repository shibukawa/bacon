//go:build !windows

package kernel

// /dev/dxg (WSL2's GPU interface) is only provided on Windows.

const dxgMinor = 258

// GPUSupported reports whether this host can give containers its GPUs
// (Kernel.GPU).
const GPUSupported = false

// dxgFile is never opened: Kernel.GPU is refused where GPUSupported is false.
type dxgFile struct{ devNull }

func newDxgFile() *dxgFile { return &dxgFile{} }
