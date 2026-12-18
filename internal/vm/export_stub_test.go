//go:build arm64 && (darwin || windows)

package vm

// IsStub reports whether m runs guest code in the stub process.
func IsStub(m *Machine) bool { return m.st != nil }

// FastCalls returns how many system calls came without an exception.
func FastCalls() int64 { return fastCalls.Load() }
