package vm

// ProbeBackends tries every backend, in the order NewMachine prefers them.
func ProbeBackends() []Probe { return []Probe{{Backend: "kvm", Err: errNoBackend}} }

// Backend names what runs the guest's code.
func (m *Machine) Backend() string { return "none" }
