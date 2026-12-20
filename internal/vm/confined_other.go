//go:build !windows

package vm

// Only Windows needs a token to make a VM (confined_windows.go).

func UsesHypervisor() bool      { return false }
func UseToken(uint64)           {}
func DropToken()                {}
func PrepareStubs(string) error { return nil }
