package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
)

// Resources are the limits of HostConfig that docker update changes, besides
// Memory. bacon keeps them and shows them in docker inspect; a container gets
// its limits when it starts.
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
	RestartPolicy *RestartPolicy `json:"RestartPolicy"`
}

// unsupportedUpdates are fields of the update request that bacon does not
// keep.
var unsupportedUpdates = []string{
	"PidsLimit", "Ulimits", "Devices", "DeviceCgroupRules", "DeviceRequests", "BlkioWeightDevice",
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

// Update changes the restart policy and the resource limits. Limits of a
// running container take effect at its next start; the warnings say so.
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
	limits := false
	setInt := func(dst *int64, v int64) {
		if v != 0 && *dst != v {
			*dst, limits = v, true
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
	if u.CpusetCpus != "" && u.CpusetCpus != host.CpusetCpus {
		host.CpusetCpus, limits = u.CpusetCpus, true
	}
	if u.CpusetMems != "" && u.CpusetMems != host.CpusetMems {
		host.CpusetMems, limits = u.CpusetMems, true
	}
	if u.BlkioWeight != 0 && u.BlkioWeight != host.BlkioWeight {
		host.BlkioWeight, limits = u.BlkioWeight, true
	}
	if u.NanoCpus != 0 { // one replaces the other, as in Docker
		host.CpuPeriod, host.CpuQuota = 0, 0
	} else if u.CpuPeriod != 0 || u.CpuQuota != 0 {
		host.NanoCpus = 0
	}
	c.Host = host
	if limits && (c.state == "running" || c.state == "restarting") {
		warnings = append(warnings, "bacon sets the memory and CPU limits of a container when it starts: the new limits take effect when the container is started again")
	}
	if err := c.saveLocked(); err != nil {
		return nil, err
	}
	c.event("update", nil)
	return warnings, nil
}
