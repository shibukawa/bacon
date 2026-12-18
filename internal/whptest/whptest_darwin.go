package whptest

import (
	"os"

	"github.com/shibukawa/bacon/internal/hvf"
)

// missing says what this machine lacks to run virtual processors, if anything.
func missing() string {
	if os.Getenv("BACON_BACKEND") == "interp" {
		return ""
	}
	switch err := hvf.Unavailable(); err {
	case nil:
		return ""
	case hvf.ErrNotSigned:
		return "needs Hypervisor.framework: run the tests signed (go test -exec tools/darwin/hvexec)"
	default:
		return err.Error()
	}
}
