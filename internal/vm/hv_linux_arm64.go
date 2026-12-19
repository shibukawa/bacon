package vm

import (
	"errors"

	"github.com/shibukawa/bacon/internal/arm64"
)

// Linux on arm64 has no backend yet. KVM would run the same EL1 stub as the
// other systems, but delivers an hvc of the guest to its own PSCI handling
// rather than to the host process (an exit would need the SMCCC filter of
// Linux 6.4, or a store to unmapped memory), and has no synchronized
// registers.

type machState struct{}

type vpState struct{}

var errNoBackend = errors.New("bacon does not run containers on Linux on arm64 yet")

func NewMachine(cfg Config) (*Machine, error) { return nil, errNoBackend }

func (m *Machine) Close() {}

func (m *Machine) bindVP(v *VCPU, idx uint32) error      { return errNoBackend }
func (m *Machine) unbindVP(v *VCPU)                      {}
func (m *Machine) cancelVP(idx uint32) error             { return nil }
func (v *VCPU) hvInit() error                            { return errNoBackend }
func (v *VCPU) getRegs(names []reg, vals []uint64) error { return errNoBackend }
func (v *VCPU) setRegs(names []reg, vals []uint64) error { return errNoBackend }
func (v *VCPU) getQ(q *[32][2]uint64) error              { return errNoBackend }
func (v *VCPU) setQ(q *[32][2]uint64) error              { return errNoBackend }
func (v *VCPU) GuestCounter() (uint64, error)            { return 0, errNoBackend }
func (v *VCPU) hvPastHvc()                               {}
func (v *VCPU) hvRun(e *vpExit) error                    { return errNoBackend }

// HostCounter returns the host's virtual counter.
func HostCounter() uint64 { return arm64.HostCounter() }

// Interpreted reports whether guest code is interpreted: there is no
// backend here at all yet.
func (m *Machine) Interpreted() bool { return false }

// WillUseKVM reports false: there is no backend here yet.
func WillUseKVM() bool { return false }
