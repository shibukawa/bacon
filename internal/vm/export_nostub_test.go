//go:build !(darwin && arm64)

package vm

// IsStub reports whether m runs guest code in the stub process.
func IsStub(m *Machine) bool { return false }
