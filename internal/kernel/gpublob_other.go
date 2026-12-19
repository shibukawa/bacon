//go:build !windows

package kernel

import "github.com/shibukawa/bacon/internal/vm"

// watchBlob does nothing: here the mapping of a resource is this process's
// own and outlives the memory's other users.
func watchBlob(*vm.PhysMem, *vm.Window, uint32) {}
