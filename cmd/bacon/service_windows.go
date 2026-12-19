package main

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/windows/registry"
)

// On Windows the service is an entry in the Run key of the user, which starts
// "bacon service start" at login: a service of Windows would run as another
// user, in a session of its own, without the user's files and BACON_HOME. That
// keeps bacon serve running, see keep.go.

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// runCommand is what the Run key starts: baconw.exe beside bacon, which runs
// it without a console window, or else bacon itself, which gets one for a
// moment (as when bacon was built with go install).
func runCommand(bacon, home string) string {
	if w := filepath.Join(filepath.Dir(bacon), "baconw.exe"); isFile(w) {
		cmd := `"` + w + `"`
		if home != "" {
			cmd += ` "BACON_HOME=` + home + `"`
		}
		return cmd + ` service start`
	}
	cmd := `"` + bacon + `" service start`
	if home != "" {
		cmd = `cmd /c set "BACON_HOME=` + home + `" && ` + cmd
	}
	return cmd
}

func (s *service) install() error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.SetStringValue("bacon", runCommand(s.bacon, s.env()["BACON_HOME"])); err != nil {
		return err
	}
	_, err = launchEngine(s.root, 0)
	return err
}

func (s *service) uninstall() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue("bacon"); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

func (s *service) installed() (bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false, nil
	}
	defer k.Close()
	_, _, err = k.GetStringValue("bacon")
	return err == nil, nil
}
