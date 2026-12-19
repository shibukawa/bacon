package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"

	"github.com/shibukawa/bacon/internal/container"
)

// Resources are the limits of HostConfig that docker update changes, besides
// Memory and PidsLimit. bacon keeps them and shows them in docker inspect. A
// running container gets new CPU limits (cpu.max, the cpuset) and the limit
// of processes at once; the memory is the RAM of its machine, which changes
// when it starts again.
type Resources struct {
	CpuShares          int64  `json:"CpuShares"`
	NanoCpus           int64  `json:"NanoCpus"`
	CpuPeriod          int64  `json:"CpuPeriod"`
	CpuQuota           int64  `json:"CpuQuota"`
	CpuRealtimePeriod  int64  `json:"CpuRealtimePeriod"`
	CpuRealtimeRuntime int64  `json:"CpuRealtimeRuntime"`
	CpusetCpus         string `json:"CpusetCpus"`
	CpusetMems         string `json:"CpusetMems"`
	BlkioWeight        uint16 `json:"BlkioWeight"`
	MemoryReservation  int64  `json:"MemoryReservation"`
	MemorySwap         int64  `json:"MemorySwap"`
	KernelMemory       int64  `json:"KernelMemory"`
}

// updateConfig is the body of POST /containers/{id}/update.
type updateConfig struct {
	Resources
	Memory        int64          `json:"Memory"`
	PidsLimit     *int64         `json:"PidsLimit"` // nil: as it is; <= 0: no limit
	RestartPolicy *RestartPolicy `json:"RestartPolicy"`
}

// unsupportedUpdates are fields of the update request that bacon does not
// keep. Docker does not update Ulimits either (docker update has no
// --ulimit).
var unsupportedUpdates = []string{
	"Ulimits", "Devices", "DeviceCgroupRules", "DeviceRequests", "BlkioWeightDevice",
	"BlkioDeviceReadBps", "BlkioDeviceWriteBps", "BlkioDeviceReadIOps", "BlkioDeviceWriteIOps",
	"MemorySwappiness", "OomKillDisable", "KernelMemoryTCP", "CgroupParent",
}

// containerUpdate is POST /containers/{id}/update (docker update).
func (s *Server) containerUpdate(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, badRequest(err.Error()))
		return
	}
	var u updateConfig
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &u); err != nil {
		writeErr(w, badRequest("invalid update: "+err.Error()))
		return
	}
	json.Unmarshal(b, &raw)
	warnings, err := c.Update(u)
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, k := range unsupportedUpdates {
		if v, ok := raw[k]; ok && !zeroJSON(v) {
			warnings = append(warnings, fmt.Sprintf("bacon does not support updating %s; it was ignored", k))
		}
	}
	writeJSON(w, 200, map[string]any{"Warnings": warnings})
}

// zeroJSON reports whether a JSON value is null, 0, false, "" or empty.
func zeroJSON(v json.RawMessage) bool {
	return slices.Contains([]string{"null", "0", "false", `""`, "[]", "{}"}, string(v))
}

// Update changes the restart policy and the resource limits. A running
// container gets the CPU limits and the limit of processes at once; a new
// memory limit takes effect at its next start, which a warning says.
func (c *Ctr) Update(u updateConfig) (warnings []string, err error) {
	warnings = []string{}
	if u.Memory != 0 && u.Memory < 6<<20 {
		return nil, badRequest("Minimum memory limit allowed is 6MB")
	}
	if u.NanoCpus != 0 && (u.CpuPeriod != 0 || u.CpuQuota != 0) {
		return nil, badRequest("Conflicting options: Nano CPUs and CPU Period/Quota cannot both be set")
	}
	if n := int64(runtime.NumCPU()); u.NanoCpus < 0 || u.NanoCpus > n*1e9 {
		return nil, badRequest(fmt.Sprintf("Range of CPUs is from 0.01 to %d.00, as there are only %d CPUs available", n, n))
	}
	if u.MemorySwap > 0 && u.Memory > 0 && u.MemorySwap < u.Memory {
		return nil, badRequest("Minimum memoryswap limit should be larger than memory limit, see usage")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == "removing" {
		return nil, conflict(fmt.Sprintf("Container %s is marked for removal and cannot be \"update\"", c.ID))
	}
	host := c.Host
	if p := u.RestartPolicy; p != nil && (p.Name != "" || p.MaximumRetryCount != 0) {
		host.RestartPolicy = *p
		if host.AutoRemove && p.restarts() {
			return nil, badRequest("Restart policy cannot be updated because AutoRemove is enabled for the container")
		}
		if err := validateRestartPolicy(host); err != nil {
			return nil, err
		}
	}
	memory := u.Memory != 0 && u.Memory != host.Memory
	setInt := func(dst *int64, v int64) {
		if v != 0 {
			*dst = v
		}
	}
	setInt(&host.Memory, u.Memory)
	setInt(&host.CpuShares, u.CpuShares)
	setInt(&host.NanoCpus, u.NanoCpus)
	setInt(&host.CpuPeriod, u.CpuPeriod)
	setInt(&host.CpuQuota, u.CpuQuota)
	setInt(&host.CpuRealtimePeriod, u.CpuRealtimePeriod)
	setInt(&host.CpuRealtimeRuntime, u.CpuRealtimeRuntime)
	setInt(&host.MemoryReservation, u.MemoryReservation)
	setInt(&host.MemorySwap, u.MemorySwap)
	setInt(&host.KernelMemory, u.KernelMemory)
	if u.CpusetCpus != "" {
		host.CpusetCpus = u.CpusetCpus
	}
	if u.CpusetMems != "" {
		host.CpusetMems = u.CpusetMems
	}
	if u.BlkioWeight != 0 {
		host.BlkioWeight = u.BlkioWeight
	}
	if u.NanoCpus != 0 { // one replaces the other, as in Docker
		host.CpuPeriod, host.CpuQuota = 0, 0
	} else if u.CpuPeriod != 0 || u.CpuQuota != 0 {
		host.NanoCpus = 0
	}
	if u.PidsLimit != nil {
		n := max(*u.PidsLimit, 0)
		host.PidsLimit = &n
	}
	var spec container.Spec
	if err := cpuLimits(host, &spec); err != nil {
		return nil, err
	}
	l := container.Limits{CPUQuota: spec.CPUQuota, CPUPeriod: spec.CPUPeriod, CpusetCpus: spec.CpusetCpus}
	if host.PidsLimit != nil {
		l.PidsLimit = int(*host.PidsLimit)
	}
	c.Host = host
	running := c.state == "running" || c.state == "restarting"
	if memory && running {
		warnings = append(warnings, "bacon cannot change the memory of a running container: the new limit takes effect when the container is started again")
	}
	if err := c.saveLocked(); err != nil {
		return nil, err
	}
	sh := c.shim
	if c.state != "running" {
		sh = nil
	}
	c.mu.Unlock()
	// Not under mu: the shim may take a while.
	if sh != nil {
		if err := sh.SetLimits(l); err != nil {
			warnings = append(warnings, "the new CPU limits and limit of processes take effect when the container is started again: "+err.Error())
		}
	}
	c.mu.Lock() // for the deferred Unlock
	c.event("update", nil)
	return warnings, nil
}
