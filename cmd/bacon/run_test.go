package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/image"
)

func TestRunFlags(t *testing.T) {
	var o runOptions
	fs := runFlags(&o)
	err := fs.Parse(strings.Fields("--cpus 1.5 --cpuset-cpus 0-1 --pids-limit 9 --ulimit nofile=10:20 --ulimit core=-1 --read-only --shm-size 1m " +
		"--sysctl net.core.somaxconn=5 --dns 1.1.1.1 --dns-search lan --dns-option ndots:2 --group-add audio --volumes-from x:ro -P --expose 80 -v /anon -v named:/n:ro,nocopy img"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := o.createRequest("img", nil)
	if err != nil {
		t.Fatal(err)
	}
	h := r.HostConfig
	got, _ := json.Marshal([]any{h.NanoCpus, h.CpusetCpus, h.PidsLimit, h.Ulimits, h.ReadonlyRootfs, h.ShmSize, h.Sysctls, h.Dns, h.DnsSearch, h.DnsOptions,
		h.GroupAdd, h.VolumesFrom, h.PublishAllPorts, r.ExposedPorts, r.Volumes, h.Binds})
	want := `[1500000000,"0-1",9,[{"Name":"nofile","Hard":20,"Soft":10},{"Name":"core","Hard":-1,"Soft":-1}],true,1048576,{"net.core.somaxconn":"5"},["1.1.1.1"],["lan"],["ndots:2"],` +
		`["audio"],["x:ro"],true,{"80/tcp":{}},{"/anon":{}},["named:/n:ro,nocopy"]]`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	for _, bad := range []runOptions{{cpus: "x"}, {ulimit: []string{"nofile"}}, {sysctl: []string{"a"}}, {shmSize: "x"}} {
		bad.entrypoint = "\x00"
		if _, err := bad.createRequest("img", nil); err == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
}

func TestBindFlag(t *testing.T) {
	abs, _ := filepath.Abs("x")
	for in, want := range map[string]string{
		"n:/d": "n:/d", "n:/d:nocopy": "n:/d:nocopy", "./x:/d:ro": abs + ":/d:ro", abs + ":/d": abs + ":/d",
	} {
		if got, err := bindFlag(in); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestSetRegistries(t *testing.T) {
	root := t.TempDir()
	defer image.SetRegistries(image.Registries{})
	os.WriteFile(settingsFile(root), []byte(`{"InsecureRegistries":["reg.lan:5000"],"RegistryMirrors":["https://m.lan"]}`), 0o600)
	if err := setRegistries(root); err != nil {
		t.Fatal(err)
	}
	if r := image.RegistrySettings(); r.Insecure[0] != "reg.lan:5000" || r.Mirrors[0] != "https://m.lan" || r.CertDirs[0] != filepath.Join(root, "certs.d") {
		t.Errorf("%+v", r)
	}
	for _, bad := range []string{`{"RegistryMirrors":["m.lan"]}`, `{"InsecureRegistries":`} {
		os.WriteFile(settingsFile(root), []byte(bad), 0o600)
		if err := setRegistries(root); err == nil || !strings.Contains(err.Error(), "settings.json") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
