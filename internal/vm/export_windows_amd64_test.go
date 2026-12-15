package vm

// WhyNoAVX says why the guest has no AVX, or nil.
func WhyNoAVX(m *Machine) error { return m.layout.why }
