package api

import (
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/container"
)

// TestCPULimits checks how the CPU fields of HostConfig become cpu.max and
// the cpuset of the container.
func TestCPULimits(t *testing.T) {
	for _, c := range []struct {
		host          HostConfig
		quota, period int64
		cpuset        string
		bad           bool
	}{
		{host: HostConfig{}},
		{host: HostConfig{Resources: Resources{NanoCpus: 1.5e9}}, quota: 150000, period: 100000},
		{host: HostConfig{Resources: Resources{CpuQuota: 50000, CpuPeriod: 200000}}, quota: 50000, period: 200000},
		{host: HostConfig{Resources: Resources{CpuQuota: -1}}},
		{host: HostConfig{Resources: Resources{CpusetCpus: "0"}}, cpuset: "0"},
		{host: HostConfig{Resources: Resources{NanoCpus: 1e9, CpuQuota: 1000}}, bad: true},
		{host: HostConfig{Resources: Resources{NanoCpus: int64(runtime.NumCPU()+1) * 1e9}}, bad: true},
		{host: HostConfig{Resources: Resources{CpuPeriod: 10}}, bad: true},
		{host: HostConfig{Resources: Resources{CpuQuota: 10}}, bad: true},
		{host: HostConfig{Resources: Resources{CpusetCpus: "0-100000"}}, bad: true},
		{host: HostConfig{Resources: Resources{CpusetCpus: "x"}}, bad: true},
	} {
		var spec container.Spec
		err := cpuLimits(c.host, &spec)
		if (err != nil) != c.bad {
			t.Errorf("%+v: %v", c.host, err)
			continue
		}
		if !c.bad && (spec.CPUQuota != c.quota || spec.CPUPeriod != c.period || spec.CpusetCpus != c.cpuset) {
			t.Errorf("%+v: quota %d period %d cpuset %q", c.host, spec.CPUQuota, spec.CPUPeriod, spec.CpusetCpus)
		}
	}
}
