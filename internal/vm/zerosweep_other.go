//go:build !darwin && !linux

package vm

import "unsafe"

const hostResidency = false

func hostResident(unsafe.Pointer, uint64) []byte { return nil }
