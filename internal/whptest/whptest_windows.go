package whptest

import "github.com/shibukawa/tct/internal/whp"

// missing says what this machine lacks to run virtual processors, if anything.
func missing() string {
	if !whp.Present() {
		return "needs the Windows Hypervisor Platform"
	}
	return ""
}
