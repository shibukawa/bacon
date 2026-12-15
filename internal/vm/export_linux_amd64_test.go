package vm

import "errors"

// WhyNoAVX says why the guest has no AVX, or nil.
func WhyNoAVX(m *Machine) error {
	if m.avx {
		return nil
	}
	return errors.New("not in KVM's CPUID")
}
