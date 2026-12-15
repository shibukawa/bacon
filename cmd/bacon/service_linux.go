package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// On Linux the service is a unit of the user's systemd.

func (s *service) unit() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "systemd", "user", "bacon.service"), nil
}

func systemctl(args ...string) error {
	out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// quote quotes a word for a unit file.
func quote(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }

func (s *service) install() error {
	p, err := s.unit()
	if err != nil {
		return err
	}
	var env string
	for k, v := range s.env() {
		env += "Environment=" + quote(k+"="+v) + "\n"
	}
	// Restart=on-failure: not after bacon serve stop, which ends it
	// successfully.
	doc := fmt.Sprintf(`[Unit]
Description=bacon serve: the Docker Engine API of bacon

[Service]
ExecStart=%s serve
%sRestart=on-failure
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, quote(s.bacon), env, s.log, s.log)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(doc), 0o644); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	return systemctl("enable", "--now", "bacon.service")
}

func (s *service) uninstall() error {
	p, err := s.unit()
	if err != nil {
		return err
	}
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return nil
	}
	systemctl("disable", "bacon.service") // leaves it running, like the others
	if err := os.Remove(p); err != nil {
		return err
	}
	return systemctl("daemon-reload")
}

func (s *service) installed() (bool, error) {
	p, err := s.unit()
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	return err == nil, nil
}
