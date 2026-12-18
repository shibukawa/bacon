package vm

func (m *PhysMem) RemapRAM() bool { return m.remapRAM() }

var RemapSelfTest = remapSelfTest

func Shareable(addr uintptr, size uint64) error { _, err := shareable(addr, size); return err }

var Alias = alias

// IsStub reports whether m runs guest code in the stub process.
func IsStub(m *Machine) bool { return m.st != nil }
