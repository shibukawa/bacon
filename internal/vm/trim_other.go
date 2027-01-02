//go:build !darwin && !linux

package vm

import (
	"errors"
	"unsafe"
)

// Elsewhere (Windows) free pages stay until their chunk is released.
const hostCanDiscard = false

func hostDiscard(addr unsafe.Pointer, size uint64) (bool, error) { return false, errors.ErrUnsupported }
