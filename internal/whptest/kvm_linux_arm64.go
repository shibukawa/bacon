package whptest

import "errors"

// bacon has no KVM backend on arm64: guest code runs in traced processes.
func kvmOpen() error { return errors.New("no KVM backend for Linux on arm64") }
