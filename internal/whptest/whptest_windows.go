package whptest

import (
	"os"
	"runtime"

	"github.com/shibukawa/bacon/internal/whp"
)

// missing says what this machine lacks to run virtual processors, if anything.
func missing() string {
	// On ARM64, the interpreter and the stub backend need nothing (the stub
	// is what runs without WHP).
	if b := os.Getenv("BACON_BACKEND"); runtime.GOARCH == "arm64" && (b == "interp" || b == "stub" || b == "" && !whp.Present()) {
		return ""
	}
	if !whp.Present() {
		return "needs the Windows Hypervisor Platform"
	}
	return ""
}
