//go:build !windows

package container

import "os"

func createCheckpoint(path string) (*os.File, error) { return os.Create(path) }

// keepCheckpoint returns 0: the copy opens the file again (see
// ckfile_windows.go).
func keepCheckpoint(f *os.File) uintptr { return 0 }

// CloseCheckpoint closes a handle from Checkpoint that was not handed on.
func CloseCheckpoint(h uintptr) {}

func removeCheckpoint(f *os.File, path string) {
	f.Close()
	os.Remove(path)
}
