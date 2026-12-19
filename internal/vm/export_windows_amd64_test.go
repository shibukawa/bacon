package vm

// CPUIDAnswered reports true: the hypervisor answers CPUID as bacon says.
func CPUIDAnswered(m *Machine) bool { return !m.HostCPUID() }

// WhyNoAVX says why the guest has no AVX, or nil.
func WhyNoAVX(m *Machine) error { return m.layout.why }
