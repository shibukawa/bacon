//go:build !linux && !darwin

package lockdown

// Status is what Apply could put in place: nothing here.
type Status struct{}

func (s Status) String() string { return "not confined" }

// Apply confines nothing: there is no confinement for this system yet (on
// Windows, an AppContainer would be the way).
func Apply(p Policy) (Status, error) { return Status{}, ErrUnsupported }
