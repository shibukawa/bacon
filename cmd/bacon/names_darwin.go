package main

import (
	"fmt"

	"github.com/shibukawa/bacon/internal/localnames"
)

const (
	systemName = "macOS"
	asAdmin    = "as root: sudo bacon install names (or uninstall)"
	trustNote  = "macOS asks for your password to trust, or to stop trusting, the certificate authority of bacon."
)

// namesAdmin creates or removes /etc/resolver/bacon.local ("install names" or
// "uninstall names") after macOS asked for the password of an
// administrator. It runs the shell commands that do it as root, not bacon.
func namesAdmin(args ...string) error {
	if len(args) != 2 || args[1] != "names" || args[0] != "install" && args[0] != "uninstall" {
		return fmt.Errorf("bacon cannot do %q as administrator", args)
	}
	return localnames.RegisterAsAdmin(args[0] == "install")
}
