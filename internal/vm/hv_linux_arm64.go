package vm

import (
	"errors"
	"fmt"
	"os"

	"github.com/shibukawa/bacon/internal/arm64"
)

// Linux on arm64 runs guest code in traced stub processes (ptrace backend,
// stub_linux_arm64.go), or interprets it (BACON_BACKEND=interp). There is
// no KVM backend: KVM would run the same EL1 stub as the other systems,
// but delivers an hvc of the guest to its own PSCI handling rather than to
// the host process (an exit would need the SMCCC filter of Linux 6.4, or a
// store to unmapped memory), and has no synchronized registers.

type machState struct {
	ip *ipMachine // the interpreter's part (interp_arm64.go)
	st *lxMachine // and the ptrace backend's, unless it only interprets
}

type vpState struct {
	ip *ipVP
}

var errNoKVM = errors.New("bacon has no KVM backend for Linux on arm64 (guest code runs in traced processes instead)")

// NewMachine makes a machine with the backend that BACON_BACKEND names:
// ptrace (the default) or interp.
func NewMachine(cfg Config) (*Machine, error) {
	switch b := os.Getenv("BACON_BACKEND"); b {
	case "", "ptrace":
		m, err := newLxMachine(cfg)
		if err != nil && b == "" {
			err = fmt.Errorf("%w (BACON_BACKEND=interp interprets guest code instead, slowly)", err)
		}
		return m, err
	case "interp":
		return newInterpMachine(cfg)
	case "kvm":
		return nil, errNoKVM
	default:
		return nil, fmt.Errorf("BACON_BACKEND=%s: not ptrace or interp", b)
	}
}

func (m *Machine) Close() {
	m.Mem.StopRelease()
	if m.st != nil {
		m.st.close()
	}
	m.Mem.Close()
	if m.st != nil {
		m.st.ram.Close()
	}
}

// bindVP makes VP idx usable by v's thread, and gives it the thread's stub.
func (m *Machine) bindVP(v *VCPU, idx uint32) error {
	m.ipBind(v, idx)
	if m.st != nil {
		s, err := m.st.bind(idx)
		if err != nil {
			m.ipUnbind(v)
			return err
		}
		v.ip.native = s
		// The stub's thread may hold another guest thread's vector
		// registers: the first run writes this one's.
		v.ip.vDirty = true
	}
	return nil
}

// unbindVP is called before v's VP goes back to the pool.
func (m *Machine) unbindVP(v *VCPU) {
	idx := v.Index
	m.ipUnbind(v)
	if m.st != nil {
		m.st.unbind(idx)
	}
}

// cancelVP makes VP i leave the guest.
func (m *Machine) cancelVP(i uint32) error {
	m.ipCancel(i)
	if m.st != nil {
		m.st.cancel(i)
	}
	return nil
}

func (v *VCPU) hvInit() error { return nil }

// hvKick: no fast path of system calls here.
func (v *VCPU) hvKick() bool { return false }

func (v *VCPU) getRegs(names []reg, vals []uint64) error {
	v.ip.getRegs(names, vals)
	return nil
}

func (v *VCPU) setRegs(names []reg, vals []uint64) error {
	v.ip.setRegs(names, vals)
	return nil
}

func (v *VCPU) getQ(q *[32][2]uint64) error {
	v.ip.getQ(q)
	return nil
}

func (v *VCPU) setQ(q *[32][2]uint64) error {
	v.ip.setQ(q)
	return nil
}

// HostCounter returns the host's virtual counter.
func HostCounter() uint64 { return arm64.HostCounter() }

// GuestCounter returns the counter the guest reads: the host's (its code
// runs on the host).
func (v *VCPU) GuestCounter() (uint64, error) { return HostCounter(), nil }

func (v *VCPU) hvPastHvc() { v.ip.pastHvc(v.scratch) }

func (v *VCPU) hvRun(e *vpExit) error { return v.ip.run(v, e) }

// WillUseKVM reports false: there is no KVM backend (guest code runs in
// stub processes, which bacon starts and traces).
func WillUseKVM() bool { return false }
