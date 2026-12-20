package vm

// ProbeBackends tries every backend, in the order NewMachine prefers them.
func ProbeBackends() []Probe {
	return []Probe{try("kvm", newKVMMachine), try("ptrace", newLxMachine), try("interp", newInterpMachine)}
}
