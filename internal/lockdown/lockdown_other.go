//go:build !linux && !windows && !darwin

package lockdown

// Status is what Apply could put in place: nothing here.
type Status struct{}

func (s Status) String() string { return "not confined" }

// Apply does nothing.
func Apply(p Policy) (Status, error) { return Status{}, nil }
