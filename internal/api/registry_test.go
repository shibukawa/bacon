package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

func TestDaemonJSON(t *testing.T) {
	defer image.SetRegistryConfig(image.RegistryConfig{})
	root := t.TempDir()
	store, err := image.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(daemonConfigFile(root), []byte(`{"insecure-registries":["myreg:5000","10.1.0.0/16"],"registry-mirrors":["https://mirror.example.com"],"debug":true}`), 0o644)
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rc := call(t, NewServer(d), "GET", "/info", "", 200)["RegistryConfig"].(map[string]any)
	if got := mustJSON(rc["InsecureRegistryCIDRs"]); got != `["127.0.0.0/8","10.1.0.0/16"]` {
		t.Errorf("CIDRs: %s", got)
	}
	idx := rc["IndexConfigs"].(map[string]any)
	if got := mustJSON(idx["myreg:5000"]); got != `{"Mirrors":[],"Name":"myreg:5000","Official":false,"Secure":false}` {
		t.Errorf("myreg: %s", got)
	}
	if got := mustJSON(idx["docker.io"].(map[string]any)["Mirrors"]); got != `["https://mirror.example.com/"]` {
		t.Errorf("mirrors: %s", got)
	}
	c := image.CurrentRegistryConfig()
	if c.CertsDir != filepath.Join(root, "certs.d") || !image.Insecure("myreg:5000") || !image.Insecure("10.1.2.3:5000") {
		t.Errorf("registry config: %+v", c)
	}
	d.Close()

	os.WriteFile(daemonConfigFile(root), []byte(`{"registry-mirrors":["mirror.example.com"]}`), 0o644)
	if _, err := NewDaemon(store); err == nil || !strings.Contains(err.Error(), "mirror") {
		t.Errorf("invalid mirror: %v", err)
	}
	os.WriteFile(daemonConfigFile(root), []byte(`{`), 0o644)
	if _, err := NewDaemon(store); err == nil || !strings.Contains(err.Error(), "daemon.json") {
		t.Errorf("invalid JSON: %v", err)
	}
}

// TestReloadDaemonJSON reads daemon.json and certs.d again, as SIGHUP does;
// a daemon.json that is not valid keeps the settings as they were.
func TestReloadDaemonJSON(t *testing.T) {
	defer image.SetRegistryConfig(image.RegistryConfig{})
	root := t.TempDir()
	store, err := image.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(daemonConfigFile(root), []byte(`{"insecure-registries":["old:5000"]}`), 0o644)
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	if _, err := image.Transport("certhost"); err != nil {
		t.Fatal(err)
	}
	mirrors := func() string {
		rc := call(t, s, "GET", "/info", "", 200)["RegistryConfig"].(map[string]any)
		return mustJSON(rc["Mirrors"])
	}

	os.WriteFile(daemonConfigFile(root), []byte(`{"insecure-registries":["new:5000"],"registry-mirrors":["https://mirror.example.com"]}`), 0o644)
	os.MkdirAll(filepath.Join(root, "certs.d", "certhost"), 0o755)
	os.WriteFile(filepath.Join(root, "certs.d", "certhost", "ca.crt"), []byte("not a certificate"), 0o644)
	if err := d.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if got := mirrors(); got != `["https://mirror.example.com/"]` {
		t.Errorf("mirrors after the reload: %s", got)
	}
	if image.Insecure("old:5000") || !image.Insecure("new:5000") {
		t.Errorf("insecure registries after the reload: %+v", image.CurrentRegistryConfig())
	}
	if _, err := image.Transport("certhost"); err == nil || !strings.Contains(err.Error(), "PEM") {
		t.Errorf("certs.d is not read again: %v", err)
	}

	os.WriteFile(daemonConfigFile(root), []byte(`{"registry-mirrors":["mirror.example.com"]}`), 0o644)
	if err := d.ReloadConfig(); err == nil || !strings.Contains(err.Error(), "mirror") {
		t.Errorf("invalid mirror: %v", err)
	}
	if got := mirrors(); got != `["https://mirror.example.com/"]` || !image.Insecure("new:5000") {
		t.Errorf("the settings changed with an invalid daemon.json: %s", got)
	}

	os.Remove(daemonConfigFile(root))
	if err := d.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if got := mirrors(); got != `[]` || image.Insecure("new:5000") {
		t.Errorf("without daemon.json: %s", got)
	}
}
