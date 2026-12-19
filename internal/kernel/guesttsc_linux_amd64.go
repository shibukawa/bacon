package kernel

import "github.com/shibukawa/bacon/internal/vm"

// guestTSC is how the guest's TSC relates to the host's. On Linux they are
// the same: in a stub without KVM the guest runs on the host, and KVM gives
// every vCPU offset 0.
type guestTSC struct{ m *vm.Machine }

// init reports whether the clocks can go by the TSC.
func (g *guestTSC) init(m *vm.Machine) bool {
	g.m = m
	return vm.TSCStable() && m.GuestTSC()
}

// offset is what the guest reads more than the host, and whether that is
// known.
func (g *guestTSC) offset() (uint64, bool) { return 0, g.m.GuestTSC() }

func (g *guestTSC) sample(*vm.VCPU) bool { return false }
func (g *guestTSC) calibrated() bool     { return true }
