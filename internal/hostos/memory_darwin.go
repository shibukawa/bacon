package hostos

import "golang.org/x/sys/unix"

// TotalMemory returns the bytes of memory of this machine, or 0.
func TotalMemory() uint64 {
	n, _ := unix.SysctlUint64("hw.memsize")
	return n
}

// Name returns the operating system with its version.
func Name() string {
	if v, err := unix.Sysctl("kern.osproductversion"); err == nil {
		return "macOS " + v
	}
	return "macOS"
}
