//go:build !windows

package shim

import (
	"os/exec"

	"github.com/shibukawa/bacon/internal/container"
)

// hostFiles is only needed on Windows.
type hostFiles struct{}

func (*hostFiles) prepare(*exec.Cmd) error                   { return nil }
func (*hostFiles) on() bool                                  { return false }
func (*hostFiles) abandon()                                  {}
func (*hostFiles) serve(int)                                 {}
func (*hostFiles) share(b []container.Bind) []container.Bind { return b }

func useHostFiles([]container.Bind) error { return nil }
