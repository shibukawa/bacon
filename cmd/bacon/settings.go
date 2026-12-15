package main

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/hostos"
)

// settings is settings.json in BACON_HOME: what the settings page of the
// monitor turned on, for the next bacon serve.
type settings struct {
	Names bool `json:",omitempty"` // <container>.bacon.local
	HTTPS bool `json:",omitempty"` // https:// for these names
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

// changeSettings reads the settings, lets f change them and writes them.
func changeSettings(root string, f func(*settings)) error {
	s := loadSettings(root)
	f(&s)
	b, _ := json.Marshal(s)
	return hostos.WritePrivate(settingsFile(root), b)
}
