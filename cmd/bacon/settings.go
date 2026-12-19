package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/image"
)

// settings is settings.json in BACON_HOME: what the settings page of the
// monitor turned on, for the next bacon serve.
type settings struct {
	Names bool `json:",omitempty"` // <container>.bacon.local
	HTTPS bool `json:",omitempty"` // https:// for these names

	PublishAll  bool   `json:",omitempty"` // ports on all addresses, see api.Daemon.SetPublishAll
	Traces      string `json:",omitempty"` // where to forward traces, as bacon serve -otlp
	PageCacheMB *int   `json:",omitempty"` // size of the shared page cache; nil: the default

	// How to reach registries, as insecure-registries and registry-mirrors
	// in daemon.json of Docker. Not on the settings page.
	InsecureRegistries []string `json:",omitempty"`
	RegistryMirrors    []string `json:",omitempty"`
}

func settingsFile(root string) string { return filepath.Join(root, "settings.json") }

// loadSettings returns the settings; all are off without the file.
func loadSettings(root string) settings {
	var s settings
	if b, err := os.ReadFile(settingsFile(root)); err == nil {
		json.Unmarshal(b, &s)
	}
	return s
}

// setRegistries tells the image package how to reach registries: from
// settings.json, and with the certificates in certs.d/HOST[:PORT] of
// BACON_HOME and of Docker.
func setRegistries(root string) error {
	var s settings
	if b, err := os.ReadFile(settingsFile(root)); err == nil {
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("%s: %w", settingsFile(root), err)
		}
	}
	r := image.Registries{Insecure: s.InsecureRegistries, Mirrors: s.RegistryMirrors, CertDirs: []string{filepath.Join(root, "certs.d")}}
	if home, err := os.UserHomeDir(); err == nil {
		r.CertDirs = append(r.CertDirs, filepath.Join(home, ".docker", "certs.d"))
	}
	if runtime.GOOS != "windows" {
		r.CertDirs = append(r.CertDirs, "/etc/docker/certs.d")
	}
	if err := image.SetRegistries(r); err != nil {
		return fmt.Errorf("%s: %w", settingsFile(root), err)
	}
	return nil
}

// changeSettings reads the settings, lets f change them and writes them.
func changeSettings(root string, f func(*settings)) error {
	s := loadSettings(root)
	f(&s)
	b, _ := json.Marshal(s)
	return hostos.WritePrivate(settingsFile(root), b)
}
