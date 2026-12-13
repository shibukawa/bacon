//go:build unix

package shim

import (
	"errors"
	"syscall"
	"time"
)

// watchProcess checks that process pid exists; the function waits until it
// has ended (it is not our child, so this polls).
func watchProcess(pid uint32) (func(time.Duration) error, error) {
	if err := syscall.Kill(int(pid), 0); err != nil {
		return nil, err
	}
	return func(d time.Duration) error {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if syscall.Kill(int(pid), 0) == syscall.ESRCH {
				return nil
			}
		}
		return errors.New("still running")
	}, nil
}
