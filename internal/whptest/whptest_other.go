//go:build !windows && !darwin

package whptest

// missing says what this machine lacks to run virtual processors, if anything.
func missing() string { return "no hypervisor backend for this OS yet" }
