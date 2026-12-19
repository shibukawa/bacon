package api

import (
	"runtime"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/hostos"
)

func TestInfoHost(t *testing.T) {
	info := call(t, testServer(t, t.TempDir()), "GET", "/info", "", 200)
	name, version := hostos.OSName()
	if mem := hostos.Memory(); mem < 1<<30 || info["MemTotal"] != float64(mem) {
		t.Errorf("MemTotal %v, host %d", info["MemTotal"], mem)
	}
	os := info["OperatingSystem"].(string)
	if !strings.Contains(os, name) || runtime.GOOS != "windows" && strings.Contains(os, "Windows") {
		t.Errorf("OperatingSystem %q on %s", os, name)
	}
	if info["OSVersion"] != version || info["NCPU"] != float64(runtime.NumCPU()) || info["KernelVersion"] != kernelRelease {
		t.Errorf("info: %v", info)
	}
	t.Log(os)
}
