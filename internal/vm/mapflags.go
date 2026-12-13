package vm

// Flags for mapping host memory into the guest physical address space; WHP
// and Hypervisor.framework use the same values.
const (
	mapRead    = 1
	mapWrite   = 2
	mapExecute = 4
)
