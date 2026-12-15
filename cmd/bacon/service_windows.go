package main

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

// On Windows the service is an entry in the Run key of the user, which starts
// "bacon service start" at login: a service of Windows would run as another
// user, in a session of its own, without the user's files and BACON_HOME.

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func (s *service) install() error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	cmd := `"` + s.bacon + `" service start`
	if v := s.env()["BACON_HOME"]; v != "" {
		cmd = `cmd /c set "BACON_HOME=` + v + `" && ` + cmd
	}
	if err := k.SetStringValue("bacon", cmd); err != nil {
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
