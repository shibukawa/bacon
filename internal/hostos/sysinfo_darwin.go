package hostos

import "golang.org/x/sys/unix"

// Memory returns the physical memory of the machine in bytes, or 0.
func Memory() uint64 {
	n, _ := unix.SysctlUint64("hw.memsize")
	return n
}

// OSName returns the name and version of the host system ("macOS 15.2"), and
// its version alone.
func OSName() (name, version string) {
	v, _ := unix.Sysctl("kern.osproductversion")
	if v == "" {
		return "macOS", ""
	}
	return "macOS " + v, v
}
