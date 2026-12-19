//go:build !linux

package lockdown

// Policy says what the confined process may still do (Linux only).
type Policy struct {
	Read, Write, Devices, Sockets []string
	Exec, Ptrace                  bool
}

// Status is what Apply could put in place: nothing here.
type Status struct {
	Landlock int
	Seccomp  bool
}

func (s Status) String() string { return "not confined" }

// Apply does nothing: other systems confine the process their own way.
func Apply(p Policy) (Status, error) { return Status{}, nil }

func Disabled() bool { return true }
func Required() bool { return false }
