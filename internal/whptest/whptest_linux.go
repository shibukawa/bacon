package whptest

import "runtime"

// missing says what this machine lacks to run virtual processors, if anything.
func missing() string {
	if runtime.GOARCH != "amd64" {
		return "no hypervisor backend for Linux on " + runtime.GOARCH + " yet"
	}
	if err := kvmOpen(); err != nil {
		return err.Error()
	}
	return ""
}
