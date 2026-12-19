// Package virgl drives virglrenderer's Venus (Vulkan) renderer, which runs
// Vulkan command streams from Mesa's Venus driver on the host's Vulkan
// (MoltenVK on macOS). The library is loaded at run time, so bacon builds and
// runs without it; only GPU containers need it. On Linux a helper process
// loads it (virgl_linux.go). On Windows it has no render server: the GPU's
// driver runs in this process (virgl_windows.go).
//
// virglrenderer keeps global state, so there is one renderer per process.
// bacon serve runs each container in its own process.
package virgl

import "errors"

// Capset IDs and blob constants of the virtio-gpu protocol.
const (
	CapsetVenus = 4

	BlobMemHost3D    = 2
	BlobFlagMappable = 1
)

// ErrUnavailable is returned when virglrenderer cannot be loaded or has no
// Venus support.
var ErrUnavailable = errors.New("virgl: virglrenderer with Venus is not available")
