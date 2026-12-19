package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/shibukawa/bacon/internal/image"
)

// The registry settings of the daemon: daemon.json in BACON_HOME takes the
// keys of Docker's daemon.json for them, and certs.d in BACON_HOME is what
// /etc/docker/certs.d is for dockerd. Both are read when bacon serve starts
// and again by Daemon.ReloadConfig (SIGHUP, as for dockerd).

// daemonConfigFile is Docker's daemon.json.
func daemonConfigFile(root string) string { return filepath.Join(root, "daemon.json") }

// daemonConfig is what bacon takes of daemon.json.
type daemonConfig struct {
	InsecureRegistries []string `json:"insecure-registries"`
	RegistryMirrors    []string `json:"registry-mirrors"`
}

// loadDaemonConfig applies daemon.json and certs.d of the store.
func loadDaemonConfig(root string) error {
	cfg := image.RegistryConfig{CertsDir: filepath.Join(root, "certs.d")}
	p := daemonConfigFile(root)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		image.SetRegistryConfig(cfg)
		return nil
	}
	if err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	var dc daemonConfig
	if err := json.Unmarshal(b, &dc); err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	var ignored []string
	for k := range keys {
		if k != "insecure-registries" && k != "registry-mirrors" {
			ignored = append(ignored, k)
		}
	}
	if len(ignored) > 0 {
		sort.Strings(ignored)
		fmt.Fprintf(os.Stderr, "bacon: %s: bacon only takes insecure-registries and registry-mirrors; ignored: %s\n", p, strings.Join(ignored, ", "))
	}
	cfg.Insecure, cfg.Mirrors = dc.InsecureRegistries, dc.RegistryMirrors
	if err := image.CheckRegistryConfig(cfg); err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	image.SetRegistryConfig(cfg)
	return nil
}

// ReloadConfig reads daemon.json and certs.d again. If daemon.json is not
// valid, the settings stay as they were and the error says why. As dockerd
// does, it reports a daemon reload event.
func (d *Daemon) ReloadConfig() error {
	if err := loadDaemonConfig(d.Store.Root); err != nil {
		return err
	}
	c := image.CurrentRegistryConfig()
	d.event("daemon", "reload", "bacon", map[string]string{
		"insecure-registries": "[" + strings.Join(c.Insecure, " ") + "]",
		"registry-mirrors":    "[" + strings.Join(c.Mirrors, " ") + "]",
	})
	return nil
}

// registryInfo is RegistryConfig of GET /info.
func registryInfo() map[string]any {
	c := image.CurrentRegistryConfig()
	cidrs := []string{"127.0.0.0/8"}
	mirrors := slices.Clone(c.Mirrors)
	if mirrors == nil {
		mirrors = []string{}
	}
	for i, m := range mirrors {
		mirrors[i] = m + "/" // as Docker shows them
	}
	index := map[string]any{"docker.io": map[string]any{"Name": "docker.io", "Mirrors": mirrors, "Secure": true, "Official": true}}
	for _, s := range c.Insecure {
		if strings.Contains(s, "/") {
			cidrs = append(cidrs, s)
		} else {
			index[s] = map[string]any{"Name": s, "Mirrors": []string{}, "Secure": false, "Official": false}
		}
	}
	return map[string]any{
		"AllowNondistributableArtifactsCIDRs": []string{}, "AllowNondistributableArtifactsHostnames": []string{},
		"InsecureRegistryCIDRs": cidrs, "IndexConfigs": index, "Mirrors": mirrors,
	}
}
