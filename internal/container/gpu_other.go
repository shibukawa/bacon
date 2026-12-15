//go:build !windows

package container

// AddGPU gives the container a virtio-gpu render node for Mesa's Venus
// Vulkan driver, backed by the host's Vulkan. The image brings Mesa
// (mesa-vulkan-drivers in Debian and Ubuntu).
func (s *Spec) AddGPU() {
	s.GPU = true
}
