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
