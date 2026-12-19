package api

import (
	"fmt"
	"runtime"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
)

// cpuLimits checks the CPU limits of a container as Docker does and puts
// them in its spec: NanoCpus (docker run --cpus) is a quota for a period of
// 100 ms.
func cpuLimits(host HostConfig, spec *container.Spec) error {
	n := int64(runtime.NumCPU())
	switch {
	case host.NanoCpus < 0:
		return badRequest("invalid CPU value: must be positive")
	case host.NanoCpus > 0 && (host.CpuPeriod != 0 || host.CpuQuota != 0):
		return badRequest("Conflicting options: Nano CPUs and CPU Period cannot both be set")
	case host.NanoCpus > n*1e9:
		return badRequest(fmt.Sprintf("Range of CPUs is from 0.01 to %d.00, as there are only %d CPUs available", n, n))
	case host.CpuPeriod != 0 && (host.CpuPeriod < 1000 || host.CpuPeriod > 1000000):
		return badRequest("CPU cfs period can not be less than 1ms (i.e. 1000) or larger than 1s (i.e. 1000000)")
	case host.CpuQuota > 0 && host.CpuQuota < 1000:
		return badRequest("CPU cfs quota can not be less than 1ms (i.e. 1000)")
	}
	if host.NanoCpus > 0 {
		spec.CPUPeriod = 100000
		spec.CPUQuota = host.NanoCpus * spec.CPUPeriod / 1e9
	} else {
		spec.CPUQuota, spec.CPUPeriod = max(host.CpuQuota, 0), host.CpuPeriod
	}
	if host.CpusetCpus != "" {
		cpus, err := kernel.ParseCPUList(host.CpusetCpus)
		if err != nil {
			return badRequest("Invalid value " + host.CpusetCpus + " for cpuset cpus")
		}
		if cpus[len(cpus)-1] >= int(n) {
			return badRequest(fmt.Sprintf("Requested CPUs are not available - requested %s, available: 0-%d", host.CpusetCpus, n-1))
		}
		spec.CpusetCpus = host.CpusetCpus
	}
	return nil
}
