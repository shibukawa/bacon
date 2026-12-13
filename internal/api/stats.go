//go:build windows

package api

import (
	"encoding/json"
	"net/http"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"github.com/shibukawa/tct/internal/shim"
)

var getSystemTimes = syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemTimes")

// systemCPU returns the time of all processors of the host, idle time
// included, in nanoseconds. Clients divide a container's CPU time by it.
func systemCPU() uint64 {
	var idle, kernel, user syscall.Filetime // kernel includes idle
	if r, _, _ := getSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r == 0 {
		return 0
	}
	n := func(f syscall.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	return (n(kernel) + n(user)) * 100
}

// statsSample is the state of a container at one moment.
type statsSample struct {
	read   time.Time
	system uint64
	st     shim.Stats
}

// cpu returns the CPUStats of the Engine API.
func (s statsSample) cpu() map[string]any {
	return map[string]any{
		"cpu_usage": map[string]any{
			"total_usage":         s.st.UserNs + s.st.SysNs,
			"usage_in_usermode":   s.st.UserNs,
			"usage_in_kernelmode": s.st.SysNs,
		},
		"system_cpu_usage": s.system,
		"online_cpus":      runtime.NumCPU(),
	}
}

// blkio returns the BlkioStats of the Engine API. All files count as one
// device.
func (s statsSample) blkio() map[string]any {
	entry := func(op string, v uint64) map[string]any {
		return map[string]any{"major": 8, "minor": 0, "op": op, "value": v}
	}
	return map[string]any{
		"io_service_bytes_recursive": []map[string]any{entry("read", s.st.ReadBytes), entry("write", s.st.WriteBytes)},
		"io_serviced_recursive":      []map[string]any{entry("read", s.st.Reads), entry("write", s.st.Writes)},
	}
}

// statsJSON returns the ContainerStats of the Engine API for the sample now
// and the one before.
func statsJSON(name, id string, prev, now statsSample) map[string]any {
	return map[string]any{
		"read": now.read.Format(time.RFC3339Nano), "preread": prev.read.Format(time.RFC3339Nano),
		"name": "/" + name, "id": id,
		"memory_stats": map[string]any{"usage": now.st.Used, "limit": now.st.Limit, "stats": map[string]any{}},
		"cpu_stats":    now.cpu(),
		"precpu_stats": prev.cpu(),
		"pids_stats":   map[string]any{"current": now.st.Threads},
		"blkio_stats":  now.blkio(),
		"networks": map[string]any{"eth0": map[string]any{
			"rx_bytes": now.st.RxBytes, "rx_packets": now.st.RxReads, "rx_errors": 0, "rx_dropped": 0,
			"tx_bytes": now.st.TxBytes, "tx_packets": now.st.TxSends, "tx_errors": 0, "tx_dropped": 0,
		}},
	}
}

func (s *Server) containerStats(w http.ResponseWriter, r *http.Request) {
	c := s.ctr(w, r)
	if c == nil {
		return
	}
	stream := !r.URL.Query().Has("stream") || qbool(r, "stream")
	sample := func() statsSample {
		c.mu.Lock()
		sh, running := c.shim, c.state == "running"
		c.mu.Unlock()
		n := statsSample{read: time.Now(), system: systemCPU()}
		if running {
			n.st, _ = sh.Stats() // zero if the container is ending
		}
		return n
	}
	pause := func() bool {
		select {
		case <-time.After(time.Second):
			return true
		case <-r.Context().Done():
			return false
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	fl, _ := w.(http.Flusher)
	var prev statsSample
	if !stream && !qbool(r, "one-shot") {
		// A single answer needs an earlier sample to tell the CPU use.
		if prev = sample(); !pause() {
			return
		}
	}
	for {
		now := sample()
		enc.Encode(statsJSON(c.Name, c.ID, prev, now))
		if fl != nil {
			fl.Flush()
		}
		if !stream || !pause() {
			return
		}
		prev = now
	}
}
