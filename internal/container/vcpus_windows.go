package container

import "runtime"

// defaultVCPUs is how many virtual processors a container has. A WHP
// partition has all of them from the start (see whp.NewPartition), so it gets
// as many as the host has CPUs, like a container of Docker sees.
func defaultVCPUs() uint32 { return uint32(runtime.NumCPU()) }
