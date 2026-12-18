package whptest

import (
	"os"

	"github.com/shibukawa/bacon/internal/hvf"
)

// missing says what this machine lacks to run virtual processors, if anything.
func missing() string {
	if b := os.Getenv("BACON_BACKEND"); b == "interp" || b == "stub" {
		return ""
	}
	switch err := hvf.Unavailable(); err {
	case nil:
		return ""
	case hvf.ErrNotSigned:
		return "needs Hypervisor.framework: run the tests signed (go test -exec tools/darwin/hvexec)"
	default:
		if os.Getenv("BACON_STUB") != "" {
			return "" // vm falls back to the stub
		}
		return err.Error()
	}
}
