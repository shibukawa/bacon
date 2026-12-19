package vm

// ProbeBackends tries every backend, in the order NewMachine prefers them.
func ProbeBackends() []Probe {
	return []Probe{
		try("kvm", newKVMMachine),
		try("systrap", func(cfg Config) (*Machine, error) { return newSEMachine(cfg, true) }),
		try("ptrace", func(cfg Config) (*Machine, error) { return newSEMachine(cfg, false) }),
	}
}
