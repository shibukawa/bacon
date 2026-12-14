package whptest

import "github.com/shibukawa/bacon/internal/hvf"

// missing says what this machine lacks to run virtual processors, if anything.
func missing() string {
	if !hvf.Present() {
		return "needs Hypervisor.framework: run the tests signed (go test -exec tools/darwin/hvexec)"
	}
	return ""
}
