//go:build !windows

package main

import "github.com/shibukawa/bacon/internal/container"

// addGPU gives the container a virtio-gpu render node for Mesa's Venus
// Vulkan driver, backed by the host's Vulkan. The image brings Mesa
// (mesa-vulkan-drivers in Debian and Ubuntu).
func addGPU(spec *container.Spec) {
	spec.GPU = true
}
