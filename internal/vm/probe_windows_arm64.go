package vm

// Backend names what runs the guest's code.
func (m *Machine) Backend() string {
	if m.st != nil {
		return "stub"
	}
	return "whp"
}
