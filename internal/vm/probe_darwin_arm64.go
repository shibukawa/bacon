package vm

import "github.com/shibukawa/bacon/internal/hvf"

// ProbeBackends tries every backend, in the order NewMachine prefers them.
// hvf.Unavailable creates and destroys a VM itself.
func ProbeBackends() []Probe {
	stub := Probe{Backend: "stub"}
	if _, stub.Err = stubPath(); stub.Err == nil {
		stub = try("stub", newStubMachine)
	}
	return []Probe{
		{Backend: "hvf", Err: hvf.Unavailable()},
		stub,
		try("interp", newInterpMachine),
	}
}

// Backend names what runs the guest's code: "hvf", "stub" or "interp". A
// stub machine has an interpreter too, for what it cannot run natively.
func (m *Machine) Backend() string {
	switch {
	case m.st != nil:
		return "stub"
	case m.ip != nil:
		return "interp"
	}
	return "hvf"
}
