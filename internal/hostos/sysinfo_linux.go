package hostos

import (
	"bufio"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// Memory returns the physical memory of the machine in bytes, or 0.
func Memory() uint64 {
	var si unix.Sysinfo_t
	if unix.Sysinfo(&si) != nil {
		return 0
	}
	return uint64(si.Totalram) * uint64(si.Unit)
}

// OSName returns the name and version of the host system ("Ubuntu 24.04.1
// LTS", with "(WSL)" under WSL), and its version alone.
func OSName() (name, version string) {
	name = "Linux"
	if f, err := os.Open("/etc/os-release"); err == nil {
		s := bufio.NewScanner(f)
		for s.Scan() {
			k, v, _ := strings.Cut(s.Text(), "=")
			v = strings.Trim(v, `"'`)
			switch k {
			case "PRETTY_NAME":
				name = v
			case "VERSION_ID":
				version = v
			}
		}
		f.Close()
	}
	if b, err := os.ReadFile("/proc/version"); err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft") {
		name += " (WSL)"
	}
	return name, version
}
