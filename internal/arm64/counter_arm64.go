package arm64

// HostCounter reads the generic timer's virtual counter (CNTVCT_EL0) of the
// host. A guest partition's counter runs at the same rate with a fixed
// offset.
func HostCounter() uint64

// CounterFreq returns the counter frequency in Hz (CNTFRQ_EL0).
func CounterFreq() uint64
