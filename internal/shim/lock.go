//go:build windows

package shim

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// ErrLocked means that another process holds a lock.
var ErrLocked = errors.New("in use by another tct process")

// Lock creates the file path and opens it for this process alone, until it is
// closed or the process ends. It waits for another holder at most for wait.
func Lock(path string, wait time.Duration) (io.Closer, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
			windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			return os.NewFile(uintptr(h), path), nil
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, &os.PathError{Op: "lock", Path: path, Err: err}
		}
		if time.Now().After(deadline) {
			return nil, &os.PathError{Op: "lock", Path: path, Err: ErrLocked}
		}
	}
}

func containerDir(root, id string) string { return filepath.Join(root, "containers", id) }

// lockContainer keeps other processes away from the files of container id.
func lockContainer(root, id string) (io.Closer, error) {
	dir := containerDir(root, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Longer than a process whose server is gone can take to end.
	l, err := Lock(filepath.Join(dir, "lock"), closeTimeout+5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("container %.12s: %w", id, err)
	}
	return l, nil
}

// Remove deletes the files of a container that has no Shim.
func Remove(root, id string) error {
	l, err := lockContainer(root, id)
	if err != nil {
		return err
	}
	l.Close()
	return os.RemoveAll(containerDir(root, id))
}
