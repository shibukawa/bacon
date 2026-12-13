package shim

import (
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

// watchProcess opens process pid; the function waits until it has ended.
func watchProcess(pid uint32) (func(time.Duration) error, error) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return nil, err
	}
	return func(d time.Duration) error {
		defer windows.CloseHandle(h)
		if ev, err := windows.WaitForSingleObject(h, uint32(d/time.Millisecond)); ev != windows.WAIT_OBJECT_0 {
			return fmt.Errorf("wait: %#x %v", ev, err)
		}
		return nil
	}, nil
}
