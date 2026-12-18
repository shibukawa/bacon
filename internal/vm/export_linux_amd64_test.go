package vm

import "errors"

// WhyNoAVX says why the guest has no AVX, or nil.
func WhyNoAVX(m *Machine) error {
	if m.avx {
		return nil
	}
	return errors.New("not in KVM's CPUID")
}

// SystrapAddrs returns where a systrap stub has the system call that its
// helper and setup use, and its control page.
func SystrapAddrs() (syscallIP, ctl uint64) {
	l, err := stEntry()
	if err != nil {
		panic(err)
	}
	return stIP(l.tramp), stCtlVA
}
