package main

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// On macOS the service is a launch agent of the user.

func (s *service) plist() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", serviceLabel+".plist"), nil
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func xmlText(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (s *service) install() error {
	p, err := s.plist()
	if err != nil {
		return err
	}
	env := ""
	for k, v := range s.env() {
		env += fmt.Sprintf("\t\t<key>%s</key><string>%s</string>\n", xmlText(k), xmlText(v))
	}
	// KeepAlive brings it back after a crash, but not after bacon serve stop,
	// which ends it successfully.
	doc := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array><string>%s</string><string>serve</string></array>
	<key>EnvironmentVariables</key>
	<dict>
%s	</dict>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
	<key>ProcessType</key><string>Interactive</string>
</dict>
</plist>
`, serviceLabel, xmlText(s.bacon), env, xmlText(s.log), xmlText(s.log))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	exec.Command("launchctl", "bootout", domain()+"/"+serviceLabel).Run() // an earlier one
	if err := os.WriteFile(p, []byte(doc), 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("launchctl", "bootstrap", domain(), p).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

func (s *service) uninstall() error {
	p, err := s.plist()
	if err != nil {
		return err
	}
	exec.Command("launchctl", "bootout", domain()+"/"+serviceLabel).Run()
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *service) installed() (bool, error) {
	p, err := s.plist()
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	return err == nil, nil
}
