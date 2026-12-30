package api

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
)

// HostResources are the fields of HostConfig about resources and the
// surroundings of the container. Those that bacon cannot follow are kept for
// docker inspect, and warnings says so.
type HostResources struct {
	// Resources; POST /containers/{id}/update changes some of them.
	Memory               int64           `json:"Memory"`
	MemorySwap           int64           `json:"MemorySwap"`
	MemoryReservation    int64           `json:"MemoryReservation"`
	MemorySwappiness     *int64          `json:"MemorySwappiness"`
	KernelMemory         int64           `json:"KernelMemory,omitempty"`
	NanoCpus             int64           `json:"NanoCpus"`
	CpuShares            int64           `json:"CpuShares"`
	CpuPeriod            int64           `json:"CpuPeriod"`
	CpuQuota             int64           `json:"CpuQuota"`
	CpuRealtimePeriod    int64           `json:"CpuRealtimePeriod"`
	CpuRealtimeRuntime   int64           `json:"CpuRealtimeRuntime"`
	CpusetCpus           string          `json:"CpusetCpus"`
	CpusetMems           string          `json:"CpusetMems"`
	PidsLimit            *int64          `json:"PidsLimit"`
	Ulimits              []Ulimit        `json:"Ulimits"`
	OomKillDisable       *bool           `json:"OomKillDisable"`
	BlkioWeight          uint16          `json:"BlkioWeight"`
	BlkioWeightDevice    json.RawMessage `json:"BlkioWeightDevice,omitempty"`
	BlkioDeviceReadBps   json.RawMessage `json:"BlkioDeviceReadBps,omitempty"`
	BlkioDeviceWriteBps  json.RawMessage `json:"BlkioDeviceWriteBps,omitempty"`
	BlkioDeviceReadIOps  json.RawMessage `json:"BlkioDeviceReadIOps,omitempty"`
	BlkioDeviceWriteIOps json.RawMessage `json:"BlkioDeviceWriteIOps,omitempty"`
	DeviceCgroupRules    []string        `json:"DeviceCgroupRules"`
	CgroupParent         string          `json:"CgroupParent"`

	OomScoreAdj     int               `json:"OomScoreAdj"`
	PublishAllPorts bool              `json:"PublishAllPorts"`
	ReadonlyRootfs  bool              `json:"ReadonlyRootfs"`
	ShmSize         int64             `json:"ShmSize"`
	Sysctls         map[string]string `json:"Sysctls,omitempty"`
	Dns             []string          `json:"Dns"`
	DnsOptions      []string          `json:"DnsOptions"`
	DnsSearch       []string          `json:"DnsSearch"`
	GroupAdd        []string          `json:"GroupAdd"`
	VolumesFrom     []string          `json:"VolumesFrom"`
	VolumeDriver    string            `json:"VolumeDriver"`
	IpcMode         string            `json:"IpcMode"`
	PidMode         string            `json:"PidMode"`
	UTSMode         string            `json:"UTSMode"`
	UsernsMode      string            `json:"UsernsMode"`
	CgroupnsMode    string            `json:"CgroupnsMode"`
	Cgroup          string            `json:"Cgroup"`
	Runtime         string            `json:"Runtime"`
	Isolation       string            `json:"Isolation"`
	LogConfig       LogConfig         `json:"LogConfig"`
	StorageOpt      map[string]string `json:"StorageOpt,omitempty"`
	Annotations     map[string]string `json:"Annotations,omitempty"`
	ContainerIDFile string            `json:"ContainerIDFile"`
	MaskedPaths     []string          `json:"MaskedPaths,omitempty"`
	ReadonlyPaths   []string          `json:"ReadonlyPaths,omitempty"`
}

// Ulimit is a limit of setrlimit; -1 is unlimited.
type Ulimit struct {
	Name string `json:"Name"`
	Hard int64  `json:"Hard"`
	Soft int64  `json:"Soft"`
}

type LogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config"`
}

// limits are those that the container's kernel knows.
func (h *HostResources) limits() kernel.Limits {
	const period = 100_000 // µs
	l := kernel.Limits{CPUQuota: max(h.CpuQuota, 0), CPUPeriod: h.CpuPeriod}
	if h.NanoCpus > 0 {
		l.CPUQuota, l.CPUPeriod = max(h.NanoCpus*period/1e9, 1000), period
	}
	if h.Memory > 0 {
		l.Memory = uint64(h.Memory)
	}
	if n, err := cpuCount(h.CpusetCpus); err == nil && n > 0 {
		if l.CPUQuota == 0 || int64(n)*1e9 < l.NanoCPUs() {
			l.CPUQuota, l.CPUPeriod = int64(n)*period, period
		}
	}
	if m, err := cpuMask(h.CpusetCpus); err == nil {
		l.Cpus = m // the affinity of the threads, and cpuset.cpus
	}
	if h.PidsLimit != nil && *h.PidsLimit > 0 {
		l.Pids = *h.PidsLimit
	}
	return l
}

// cpuMask is the mask of a list of processors like "0-2,5" (0 for ""). The
// processors must exist, as in Docker.
func cpuMask(s string) (uint64, error) {
	n, err := cpuCount(s)
	if err != nil || n == 0 {
		return 0, err
	}
	ncpu := min(runtime.NumCPU(), 64)
	var m uint64
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		from, to, isRange := strings.Cut(part, "-")
		a, _ := strconv.Atoi(from)
		b := a
		if isRange {
			b, _ = strconv.Atoi(to)
		}
		if b >= ncpu {
			return 0, fmt.Errorf("Requested CPUs are not available - requested %s, available: 0-%d", s, ncpu-1)
		}
		for i := a; i <= b; i++ {
			m |= 1 << i
		}
	}
	return m, nil
}

// cpuCount is how many processors a list like "0-2,5" has.
func cpuCount(s string) (int, error) {
	set := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		from, to, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(from)
		b := a
		if err == nil && isRange {
			b, err = strconv.Atoi(to)
		}
		if err != nil || a < 0 || b < a || b > 1<<16 {
			return 0, fmt.Errorf("invalid CPU list %q", s)
		}
		for i := a; i <= b; i++ {
			set[i] = true
		}
	}
	return len(set), nil
}

func (u Ulimit) check() (resource int, limit [2]uint64, err error) {
	n, ok := kernel.RlimitNumber(u.Name)
	if !ok {
		return 0, limit, fmt.Errorf("invalid ulimit type: %s", u.Name)
	}
	if u.Hard != -1 && (u.Soft > u.Hard || u.Soft == -1) {
		return 0, limit, fmt.Errorf("ulimit soft limit must be less than or equal to hard limit: %d > %d", u.Soft, u.Hard)
	}
	return n, [2]uint64{uint64(u.Soft), uint64(u.Hard)}, nil // -1 is RLIM_INFINITY
}

// sysctlName matches the sysctls that belong to a container, not to the host.
var sysctlName = regexp.MustCompile(`^(net\.[\w.\-/]+|fs\.mqueue\.\w+|kernel\.(domainname|msgmax|msgmnb|msgmni|sem|shmall|shmmax|shmmni|shm_rmid_forced))$`)

// unixMode is the mode of a Go os.FileMode, which TmpfsOptions.Mode is: the
// docker CLI sends the sticky bit of 1777 as os.ModeSticky.
func unixMode(m uint32) uint32 {
	out := m & 0o7777
	for bit, unix := range map[os.FileMode]uint32{os.ModeSticky: 0o1000, os.ModeSetgid: 0o2000, os.ModeSetuid: 0o4000} {
		if os.FileMode(m)&bit != 0 {
			out |= unix
		}
	}
	return out
}

// check refuses settings that make no sense or cannot be followed at all.
func (h *HostConfig) check() error {
	if ref, ok := h.sharesNetwork(); ok {
		what := ""
		switch {
		case ref == "":
			return badRequest("invalid container format container:<name|id>")
		case len(h.Links) > 0:
			what = "container type network can't be used with links. This would result in undefined behavior"
		case len(h.Dns) > 0:
			what = "dns and the network mode"
		case len(h.ExtraHosts) > 0:
			what = "custom host-to-IP mapping and the network mode"
		case len(h.PortBindings) > 0 || h.PublishAllPorts:
			what = "port publishing and the container type network mode"
		}
		if what != "" {
			return badRequest("conflicting options: " + what)
		}
	}
	if h.NanoCpus < 0 || h.CpuQuota < 0 && h.CpuQuota != -1 || h.CpuPeriod < 0 {
		return badRequest("invalid CPU limit: it must not be negative")
	}
	if h.NanoCpus > 0 && (h.CpuQuota > 0 || h.CpuPeriod > 0) {
		return badRequest("conflicting options: Nano CPUs and CPU period or quota cannot both be set")
	}
	if _, err := cpuMask(h.CpusetCpus); err != nil {
		return badRequest(err.Error())
	}
	if n := int64(runtime.NumCPU()); h.NanoCpus > n*1e9 {
		return badRequest(fmt.Sprintf("Range of CPUs is from 0.01 to %d.00, as there are only %d CPUs available", n, n))
	}
	if h.CpuPeriod != 0 && (h.CpuPeriod < 1000 || h.CpuPeriod > 1000000) {
		return badRequest("CPU cfs period can not be less than 1ms (i.e. 1000) or larger than 1s (i.e. 1000000)")
	}
	if h.CpuQuota > 0 && h.CpuQuota < 1000 {
		return badRequest("CPU cfs quota can not be less than 1ms (i.e. 1000)")
	}
	if h.Memory < 0 {
		return badRequest("invalid memory limit: it must not be negative")
	}
	if h.MemorySwap > 0 && h.Memory > 0 && h.MemorySwap < h.Memory {
		return badRequest("Minimum memoryswap limit should be larger than memory limit, see usage")
	}
	if h.ShmSize < 0 {
		return badRequest("SHM size can not be less than 0")
	}
	for _, u := range h.Ulimits {
		if _, _, err := u.check(); err != nil {
			return badRequest(err.Error())
		}
	}
	for k := range h.Sysctls {
		if !sysctlName.MatchString(k) {
			return badRequest(fmt.Sprintf("sysctl %q is not of a container: only net.*, fs.mqueue.* and those of System V IPC in kernel.* can be set", k))
		}
	}
	for _, a := range h.Dns {
		if _, err := netip.ParseAddr(a); err != nil {
			return badRequest("invalid IP address for a DNS server: " + a)
		}
	}
	for p, o := range h.Tmpfs {
		if _, err := container.ParseTmpfs(p, o); err != nil {
			return badRequest(err.Error())
		}
	}
	for _, m := range h.Mounts {
		if !path.IsAbs(m.Target) {
			return badRequest(fmt.Sprintf("invalid mount config for type %q: invalid mount path: '%s' mount path must be absolute", m.Type, m.Target))
		}
		switch m.Type {
		case "", "bind", "volume", "tmpfs":
		default:
			return badRequest(fmt.Sprintf("mounts of type %q are not supported", m.Type))
		}
	}
	return nil
}

// warnings are the settings that do nothing here, for the response to
// docker create.
func (h *HostConfig) warnings() []string {
	out := []string{}
	ignored := func(is bool, what string) {
		if is {
			out = append(out, what+" is not supported by bacon and was ignored.")
		}
	}
	if len(h.PortBindings) > 0 || h.PublishAllPorts {
		switch h.NetworkMode {
		case "host":
			out = append(out, "Published ports are discarded when using host network mode")
		case "none":
			out = append(out, "Published ports are discarded when using the network mode none")
		}
	}
	ignored(h.CpuShares != 0, "The CPU weight (--cpu-shares)")
	ignored(h.CpuRealtimePeriod != 0 || h.CpuRealtimeRuntime != 0, "Real-time scheduling (--cpu-rt-*)")
	ignored(h.CpusetMems != "", "The choice of memory nodes (--cpuset-mems)")
	ignored(h.MemoryReservation != 0, "The soft limit of memory (--memory-reservation)")
	ignored(h.MemorySwap == -1 || h.MemorySwap > h.Memory, "Swap space (--memory-swap)")
	ignored(h.MemorySwappiness != nil && *h.MemorySwappiness != -1, "--memory-swappiness")
	ignored(h.KernelMemory != 0, "--kernel-memory")
	ignored(h.OomKillDisable != nil && *h.OomKillDisable, "--oom-kill-disable")
	ignored(h.OomScoreAdj != 0, "--oom-score-adj")
	blkio := h.BlkioWeight != 0
	for _, r := range []json.RawMessage{h.BlkioWeightDevice, h.BlkioDeviceReadBps, h.BlkioDeviceWriteBps, h.BlkioDeviceReadIOps, h.BlkioDeviceWriteIOps} {
		if s := string(r); s != "" && s != "null" && s != "[]" {
			blkio = true
		}
	}
	ignored(blkio, "The limit of disk I/O (--blkio-weight, --device-read-bps and so on)")
	ignored(len(h.DeviceCgroupRules) > 0, "--device-cgroup-rule")
	ignored(h.CgroupParent != "", "--cgroup-parent")
	ignored(len(h.StorageOpt) > 0, "--storage-opt")
	ignored(h.VolumeDriver != "" && h.VolumeDriver != "local", "The volume driver "+h.VolumeDriver)
	ignored(h.Isolation != "" && h.Isolation != "default", "--isolation")
	shared := func(mode string) bool { return mode == "host" || strings.HasPrefix(mode, "container:") }
	ignored(shared(h.IpcMode), "Sharing System V IPC and /dev/shm (--ipc="+h.IpcMode+")")
	ignored(shared(h.PidMode), "Sharing processes (--pid="+h.PidMode+")")
	ignored(shared(h.UTSMode), "Sharing the host name (--uts="+h.UTSMode+")")
	switch h.Runtime {
	case "", "bacon", "runc", "io.containerd.runc.v2":
	case "nvidia":
		ignored(true, "The runtime nvidia (use --gpus)")
	default:
		ignored(true, "The runtime "+h.Runtime)
	}
	switch h.LogConfig.Type {
	case "", "json-file", "local":
	default:
		ignored(true, "The log driver "+h.LogConfig.Type+" (docker logs has the output)")
	}
	for p := range h.PortBindings {
		ignored(strings.HasSuffix(p, "/sctp"), "The protocol of port "+p)
	}
	sort.Strings(out)
	return out
}

// applyResources puts the settings into the spec of the container.
func (c *Ctr) applyResources(s *container.Spec) error {
	h := &c.Host
	s.Limits = h.limits()
	for _, u := range h.Ulimits {
		n, l, err := u.check()
		if err != nil {
			return badRequest(err.Error())
		}
		if s.Rlimits == nil {
			s.Rlimits = map[int][2]uint64{}
		}
		s.Rlimits[n] = l
	}
	s.ShmSize, s.Sysctls, s.ReadOnlyRoot, s.GroupAdd = uint64(h.ShmSize), h.Sysctls, h.ReadonlyRootfs, h.GroupAdd
	s.Init = h.Init != nil && *h.Init
	s.DNSSearch, s.DNSOptions = h.DnsSearch, h.DnsOptions
	for _, a := range h.Dns {
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return badRequest(err.Error())
		}
		s.DNS = append(s.DNS, ip)
	}
	tmpfs := func(p, opts string) error {
		if path.Clean(p) == "/" {
			return nil // Spec.MemFS
		}
		t, err := container.ParseTmpfs(p, opts)
		if err != nil {
			return badRequest(err.Error())
		}
		s.Tmpfs = append(s.Tmpfs, t)
		return nil
	}
	for _, p := range slices.Sorted(maps.Keys(h.Tmpfs)) {
		if err := tmpfs(p, h.Tmpfs[p]); err != nil {
			return err
		}
	}
	for _, m := range h.Mounts {
		if m.Type != "tmpfs" {
			continue
		}
		var opts []string
		if m.ReadOnly {
			opts = append(opts, "ro")
		}
		if o := m.TmpfsOptions; o != nil {
			if o.SizeBytes > 0 {
				opts = append(opts, "size="+strconv.FormatInt(o.SizeBytes, 10))
			}
			if o.Mode != 0 {
				opts = append(opts, "mode="+strconv.FormatUint(uint64(unixMode(o.Mode)), 8))
			}
		}
		if err := tmpfs(m.Target, strings.Join(opts, ",")); err != nil {
			return err
		}
	}
	return nil
}

// sharesNetwork reports whether the container uses the network of another one,
// and of which.
func (h *HostConfig) sharesNetwork() (ref string, ok bool) {
	return strings.CutPrefix(h.NetworkMode, "container:")
}

// isolated reports whether the container has no network but loopback.
func (h *HostConfig) isolated() bool { return h.NetworkMode == "none" }

// portBindings are the ports to publish: with PublishAllPorts (-P) also the
// exposed ones, each on a free port of the host, and an Android container's
// adbd (withADB).
func (c *Ctr) portBindings() map[string][]PortBinding {
	if c.Host.isolated() || c.Host.NetworkMode == "host" {
		return nil // as in Docker; --network host publishes them all
	}
	if !c.Host.PublishAllPorts {
		return c.withADB(c.Host.PortBindings)
	}
	out := c.withADB(maps.Clone(c.Host.PortBindings))
	if out == nil {
		out = map[string][]PortBinding{}
	}
	for p := range c.effective().ExposedPorts {
		if !strings.Contains(p, "/") {
			p += "/tcp"
		}
		if len(out[p]) == 0 {
			out[p] = []PortBinding{{HostPort: "0"}}
		}
	}
	return out
}

// UpdateRequest is the body of POST /containers/{id}/update: the resources of
// HostConfig and the restart policy. Zero values leave a setting as it is.
type UpdateRequest struct {
	HostResources
	RestartPolicy RestartPolicy `json:"RestartPolicy"`
}

// Update changes the limits and the restart policy of a container.
func (d *Daemon) Update(c *Ctr, req UpdateRequest) (warnings []string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == "removing" {
		return nil, conflict("container is being removed")
	}
	h := c.Host
	was := h.limits()
	set := func(to *int64, v int64) {
		if v != 0 {
			*to = v
		}
	}
	if req.NanoCpus != 0 {
		h.CpuQuota, h.CpuPeriod = 0, 0
	} else if req.CpuQuota != 0 || req.CpuPeriod != 0 {
		h.NanoCpus = 0
	}
	set(&h.NanoCpus, req.NanoCpus)
	set(&h.CpuQuota, req.CpuQuota)
	set(&h.CpuPeriod, req.CpuPeriod)
	set(&h.Memory, req.Memory)
	set(&h.MemorySwap, req.MemorySwap)
	set(&h.MemoryReservation, req.MemoryReservation)
	set(&h.CpuShares, req.CpuShares)
	if req.MemorySwap == 0 && h.MemorySwap > 0 && h.MemorySwap < h.Memory {
		h.MemorySwap = h.Memory
	}
	h.CpusetCpus = cmp.Or(req.CpusetCpus, h.CpusetCpus)
	h.CpusetMems = cmp.Or(req.CpusetMems, h.CpusetMems)
	if req.BlkioWeight != 0 {
		h.BlkioWeight = req.BlkioWeight
	}
	if req.PidsLimit != nil {
		h.PidsLimit = req.PidsLimit
	}
	if req.RestartPolicy.Name != "" {
		h.RestartPolicy = req.RestartPolicy
	}
	if err := h.check(); err != nil {
		return nil, err
	}
	if err := validateRestartPolicy(h); err != nil {
		return nil, err
	}
	asked := HostConfig{HostResources: req.HostResources}
	warnings = asked.warnings()
	c.Host = h
	if now := h.limits(); now != was && c.state == "running" {
		if now.Memory != was.Memory {
			warnings = append(warnings, "The memory of a running container cannot change: the new limit applies from its next start.")
		}
		now.Memory = was.Memory
		c.shim.SetLimits(now)
	}
	if err := c.saveLocked(); err != nil {
		return nil, err
	}
	return warnings, nil
}

// ---- pause ----

// Pause stops all processes of the container until Unpause.
func (c *Ctr) Pause() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != "running" {
		return conflict(fmt.Sprintf("Container %s is not running", c.ID[:12]))
	}
	if c.paused {
		return conflict(fmt.Sprintf("Container %s is already paused", c.ID[:12]))
	}
	if err := c.shim.Pause(); err != nil {
		return &apiError{500, "cannot pause container " + c.ID[:12] + ": " + err.Error()}
	}
	c.paused = true
	c.event("pause", nil)
	return nil
}

// Unpause lets a paused container continue.
func (c *Ctr) Unpause() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.paused {
		return conflict(fmt.Sprintf("Container %s is not paused", c.ID[:12]))
	}
	if err := c.unpauseLocked(); err != nil {
		return &apiError{500, "cannot unpause container " + c.ID[:12] + ": " + err.Error()}
	}
	c.event("unpause", nil)
	return nil
}

// unpauseLocked makes sure that the container can act, as it has to when it
// is being stopped. The caller holds c.mu.
func (c *Ctr) unpauseLocked() error {
	if !c.paused {
		return nil
	}
	c.paused = false
	return c.shim.Unpause()
}

// shownStateLocked is the state as the API has it. The caller holds c.mu.
func (c *Ctr) shownStateLocked() string {
	if c.paused && c.state == "running" {
		return "paused"
	}
	return c.state
}

func (c *Ctr) shownState() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shownStateLocked()
}

func (c *Ctr) errPaused(do string) error {
	return conflict(fmt.Sprintf("Container %s is paused, unpause the container before %s", c.ID, do))
}
