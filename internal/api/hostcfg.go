package api

import (
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
)

// portBindings returns the ports the container publishes: those of
// PortBindings and, with PublishAllPorts (docker run -P), every port the
// container or its image exposes on a free port of the host. Containers with
// the network of the host or none publish nothing.
func (c *Ctr) portBindings() map[string][]PortBinding {
	if m := c.Host.NetworkMode; m == "host" || m == "none" {
		return nil // see Ctr.spec
	}
	if !c.Host.PublishAllPorts {
		return c.Host.PortBindings
	}
	out := maps.Clone(c.Host.PortBindings)
	if out == nil {
		out = map[string][]PortBinding{}
	}
	for port := range merged(c.Image.Config.Config.ExposedPorts, c.Config.ExposedPorts) {
		key := port
		if !strings.Contains(key, "/") {
			key += "/tcp"
		}
		_, a := out[key]
		_, b := out[strings.TrimSuffix(key, "/tcp")]
		if !a && !b {
			out[key] = []PortBinding{{HostPort: "0"}}
		}
	}
	return out
}

// checkHostConfig rejects what bacon cannot do as asked and returns warnings
// for what it does differently, for the response of the create request.
func checkHostConfig(host HostConfig) (warnings []string, err error) {
	if mode := host.NetworkMode; strings.HasPrefix(mode, "container:") {
		return nil, badRequest("network mode " + mode + " is not supported by bacon: every container has a network stack of its own, which other containers cannot share")
	}
	switch host.NetworkMode {
	case "host":
		if len(host.PortBindings) > 0 || host.PublishAllPorts {
			warnings = append(warnings, "Published ports are discarded when using host network mode")
		}
	case "none":
		if len(host.PortBindings) > 0 || host.PublishAllPorts {
			warnings = append(warnings, "Published ports are discarded when using the network mode none")
		}
	}
	for k := range host.Sysctls {
		if err := checkSysctl(k, host.NetworkMode); err != nil {
			return nil, err
		}
	}
	for _, u := range host.Ulimits {
		if _, ok := kernel.RlimitByName(u.Name); !ok {
			return nil, badRequest(fmt.Sprintf("invalid ulimit type: %s", u.Name))
		}
		if u.Soft > u.Hard && u.Hard >= 0 {
			return nil, badRequest(fmt.Sprintf("ulimit soft limit must be less than or equal to hard limit: %d > %d", u.Soft, u.Hard))
		}
	}
	for _, s := range host.DNS {
		if _, err := netip.ParseAddr(s); err != nil {
			return nil, badRequest(fmt.Sprintf("%s is not an ip address", s))
		}
	}
	if host.ShmSize < 0 {
		return nil, badRequest("SHM size can not be less than 0")
	}
	for _, m := range []struct{ name, mode string }{
		{"PID", host.PidMode}, {"IPC", host.IpcMode}, {"UTS", host.UTSMode}, {"user", host.UsernsMode},
	} {
		switch m.mode {
		case "", "private", "shareable", "none":
		default:
			warnings = append(warnings, fmt.Sprintf("bacon does not support the %s namespace mode %q: the container has its own", m.name, m.mode))
		}
	}
	if r := host.Runtime; r != "" && r != "runc" && r != "bacon" {
		warnings = append(warnings, fmt.Sprintf("bacon ignores the runtime %q: containers always run in bacon's kernel", r))
	}
	return warnings, nil
}

// checkSysctl accepts the sysctls of the kernel namespaces a container has
// of its own, as runc does.
func checkSysctl(key, networkMode string) error {
	switch {
	case key == "kernel.hostname":
		return badRequest(fmt.Sprintf("sysctl %q is not allowed as it conflicts with the hostname of the container (use --hostname)", key))
	case key == "kernel.domainname",
		strings.HasPrefix(key, "fs.mqueue."),
		key == "kernel.msgmax", key == "kernel.msgmnb", key == "kernel.msgmni", key == "kernel.sem",
		key == "kernel.shmall", key == "kernel.shmmax", key == "kernel.shmmni", key == "kernel.shm_rmid_forced":
		return nil
	case strings.HasPrefix(key, "net."):
		if networkMode == "host" {
			return badRequest(fmt.Sprintf("sysctl %q not allowed in host network namespace", key))
		}
		return nil
	}
	return badRequest(fmt.Sprintf("sysctl %q is not in a separate kernel namespace", key))
}

// rlimits are the Ulimits as the kernel takes them.
func rlimits(us []Ulimit) map[int][2]uint64 {
	if len(us) == 0 {
		return nil
	}
	lim := func(v int64) uint64 {
		if v < 0 {
			return ^uint64(0) // unlimited
		}
		return uint64(v)
	}
	out := map[int][2]uint64{}
	for _, u := range us {
		if res, ok := kernel.RlimitByName(u.Name); ok {
			out[res] = [2]uint64{lim(u.Soft), lim(u.Hard)}
		}
	}
	return out
}

// tmpfsMounts returns the file systems in memory that the request asks for
// (--tmpfs and --mount type=tmpfs). One on / keeps the writable layer in
// memory instead (Spec.MemFS).
func tmpfsMounts(host HostConfig) ([]container.Tmpfs, error) {
	var out []container.Tmpfs
	for _, p := range slices.Sorted(maps.Keys(host.Tmpfs)) {
		t := container.Tmpfs{Path: p}
		for _, o := range strings.Split(host.Tmpfs[p], ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(o), "=")
			var err error
			switch k {
			case "size":
				t.Size, err = parseSize(v)
			case "mode":
				var m uint64
				m, err = strconv.ParseUint(v, 8, 32)
				t.Mode = uint32(m)
			}
			if err != nil {
				return nil, badRequest(fmt.Sprintf("invalid tmpfs option %q for %s", o, p))
			}
		}
		out = append(out, t)
	}
	for _, m := range host.Mounts {
		if m.Type != "tmpfs" {
			continue
		}
		t := container.Tmpfs{Path: m.Target}
		if o := m.TmpfsOptions; o != nil {
			fm := os.FileMode(o.Mode) // in the bits of Go
			t.Size, t.Mode = o.SizeBytes, uint32(fm.Perm())
			for bit, mode := range map[os.FileMode]uint32{os.ModeSticky: 0o1000, os.ModeSetgid: 0o2000, os.ModeSetuid: 0o4000} {
				if fm&bit != 0 {
					t.Mode |= mode
				}
			}
			if t.Size < 0 {
				return nil, badRequest("invalid tmpfs size")
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// parseSize reads a size like 64m, 1g or 1024 (bytes).
func parseSize(s string) (int64, error) {
	mult := int64(1)
	switch strings.ToLower(s[len(s)-min(len(s), 1):]) {
	case "k":
		mult = 1 << 10
	case "m":
		mult = 1 << 20
	case "g":
		mult = 1 << 30
	}
	if mult != 1 {
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n * mult, nil
}
