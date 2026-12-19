package vm

// Probe is what came of trying one backend: whether a machine could be
// created with it on this system.
type Probe struct {
	Backend string
	Err     error // why it cannot run guest code here, or nil
}

// probeConfig is a machine that is quick to create: RAM is committed only
// when the guest touches it.
var probeConfig = Config{RAM: 256 << 20, VCPU: 1}

func try(name string, newMachine func(Config) (*Machine, error)) Probe {
	m, err := newMachine(probeConfig)
	if err == nil {
		m.Close()
	}
	return Probe{Backend: name, Err: err}
}

// Selected creates a machine as bacon serve does and says which backend it
// got, or why there is none.
func Selected() (string, error) {
	m, err := NewMachine(probeConfig)
	if err != nil {
		return "", err
	}
	defer m.Close()
	return m.Backend(), nil
}
