package whptest

import (
	"os"
	"runtime"

	"github.com/shibukawa/bacon/internal/whp"
)

// missing says what this machine lacks to run virtual processors, if anything.
// On ARM64, the interpreter (BACON_BACKEND=interp) needs nothing.
func missing() string {
	if runtime.GOARCH == "arm64" && os.Getenv("BACON_BACKEND") == "interp" {
		return ""
	}
	if !whp.Present() {
		return "needs the Windows Hypervisor Platform"
	}
	return ""
}
