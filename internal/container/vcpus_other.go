//go:build !windows

package container

// defaultVCPUs is how many virtual processors a container has. They are
// created when threads first need them, so a generous number costs nothing.
func defaultVCPUs() uint32 { return 64 }
