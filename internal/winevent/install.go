//go:build windows

package winevent

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// ErrNotElevated means that the caller lacks administrator rights.
var ErrNotElevated = errors.New("administrator rights are required")

// installDir is writable only for administrators, as the event log service
// reads what is in there.
func installDir() (string, error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return "", ErrNotElevated
	}
	// Not from the environment, which an unprivileged user can set.
	p, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	return filepath.Join(p, "tct"), err
}

func wevtutil(args ...string) error {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	out, err := exec.Command(filepath.Join(sys, "wevtutil.exe"), args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("wevtutil %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

const (
	dllName      = "tct-events.dll"
	manifestName = "tct-events.man"
)

// Install registers the event log, replacing an earlier registration. Running
// containers appear in it from then on.
func Install() error {
	dir, err := installDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	dll, man := filepath.Join(dir, dllName), filepath.Join(dir, manifestName)
	want := resourceDLL()
	if have, err := os.ReadFile(dll); err != nil || !bytes.Equal(have, want) {
		if err := os.WriteFile(dll, want, 0o644); err != nil {
			return fmt.Errorf("%w (close Event Viewer if it is open)", err)
		}
	}
	if _, err := os.Stat(man); err == nil {
		if err := wevtutil("um", man); err != nil {
			return err
		}
	}
	if err := os.WriteFile(man, manifest(dll), 0o644); err != nil {
		return err
	}
	return wevtutil("im", man)
}

// Uninstall removes the registration.
func Uninstall() error {
	dir, err := installDir()
	if err != nil {
		return err
	}
	man := filepath.Join(dir, manifestName)
	if _, err := os.Stat(man); errors.Is(err, fs.ErrNotExist) {
		return errors.New("the event log is not installed")
	}
	if err := wevtutil("um", man); err != nil {
		return err
	}
	if err := os.Remove(man); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, dllName)); err != nil {
		return fmt.Errorf("%w (close Event Viewer and delete it)", err)
	}
	os.Remove(dir) // unless something else is in it
	return nil
}
