//go:build !darwin && !linux

package kernel

import "errors"

// sendQueued cannot tell here: close waits only until bacon has handed
// all the data to the host's socket.
func sendQueued(fd uintptr) (int, error) {
	return 0, errors.ErrUnsupported
}
