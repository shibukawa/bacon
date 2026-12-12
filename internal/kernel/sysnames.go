//go:build windows

package kernel

func sysName(nr uint64) string {
	if s, ok := sysNames[nr]; ok {
		return s
	}
	return "syscall_" + itoa(int(nr))
}
