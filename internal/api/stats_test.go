package api

import (
	"encoding/json"
	"runtime"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/hostos"

	"github.com/shibukawa/bacon/internal/shim"
)

func TestStatsCPU(t *testing.T) {
	prev := statsSample{system: 1000}
	now := statsSample{system: 1000 + uint64(runtime.NumCPU())*100, st: shim.Stats{Used: 5, Limit: 10}}
	prev.st.UserNs, now.st.UserNs, now.st.SysNs = 50, 120, 30
	b, err := json.Marshal(statsJSON("web", "1", prev, now))
	if err != nil {
		t.Fatal(err)
	}
	type cpu struct {
		Usage struct {
			Total uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		System uint64 `json:"system_cpu_usage"`
		CPUs   uint64 `json:"online_cpus"`
	}
	var v struct {
		CPU cpu `json:"cpu_stats"`
		Pre cpu `json:"precpu_stats"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	// What the docker CLI computes: one processor of all is busy.
	if got := (v.CPU.Usage.Total - v.Pre.Usage.Total) * v.CPU.CPUs * 100 / (v.CPU.System - v.Pre.System); got != 100 {
		t.Errorf("CPU %d%%, want 100%%: %s", got, b)
	}
}

func TestSystemCPU(t *testing.T) {
	a := hostos.SystemCPU()
	time.Sleep(200 * time.Millisecond)
	got := time.Duration(hostos.SystemCPU()-a) / time.Duration(runtime.NumCPU())
	if got < 100*time.Millisecond || got > 2*time.Second {
		t.Errorf("%v passed on each processor in 200ms", got)
	}
}
