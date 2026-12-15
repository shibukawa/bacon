package main

import (
	"os"

	"github.com/shibukawa/bacon/internal/localnames"
)

const (
	systemName = "Windows"
	asAdmin    = "in a terminal opened as administrator"
	trustNote  = "Windows asks whether to trust, or to stop trusting, the certificate authority of bacon."
)

// namesAdmin runs bacon as administrator with args, like "install names".
// Windows asks the user first.
func namesAdmin(args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return localnames.RunAsAdmin(exe, args...)
}
