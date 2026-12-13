//go:build !windows

package shim

import "errors"

// Checkpoints are handed on as files only on Windows (see
// container.Checkpoint).

func takeHandle(pid int, h uint64) (uintptr, error) { return 0, errors.ErrUnsupported }
func giveHandle(pid int, h uintptr) (uint64, error) { return 0, errors.ErrUnsupported }
func closeHandle(h uintptr)                         {}
