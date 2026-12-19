package vm

// HostTSC reads the time stamp counter of this CPU, in order with the
// loads before it (LFENCE; RDTSC).
func HostTSC() uint64

func hostCPUID(leaf, sub uint32) (a, b, c, d uint32)
