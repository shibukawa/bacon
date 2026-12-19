package vm

// ProbeBackends tries every backend, in the order NewMachine prefers them.
func ProbeBackends() []Probe {
	return []Probe{{Backend: "kvm", Err: errNoKVM}, try("ptrace", newLxMachine), try("interp", newInterpMachine)}
}

// Backend names what runs the guest's code: "ptrace" or "interp".
func (m *Machine) Backend() string {
	if m.st != nil {
		return "ptrace"
	}
	return "interp"
}
