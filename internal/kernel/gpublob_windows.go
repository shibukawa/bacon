package kernel

import (
	"github.com/shibukawa/bacon/internal/virgl"
	"github.com/shibukawa/bacon/internal/vm"
)

// watchBlob keeps the guest from the memory of a mapped resource once the
// GPU driver frees it, as a guest can ask for (vkFreeMemory) while it has it
// mapped: something else of this process may be there next.
func watchBlob(mem *vm.PhysMem, w *vm.Window, res uint32) {
	virgl.OnGone(res, func() { mem.DetachWindow(w) })
}
