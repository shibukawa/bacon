package api

import (
	"cmp"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/vm"
)

var backendNames = map[string]string{
	"whp": "Windows Hypervisor Platform", "hvf": "Hypervisor.framework", "kvm": "KVM",
	"ptrace": "traced processes", "interp": "an interpreter",
}

// backend is what runs the programs of containers here.
var backend = sync.OnceValue(func() string {
	if runtime.GOOS == "windows" {
		return "whp" // there is no other
	}
	b, err := vm.Selected()
	if err != nil {
		return ""
	}
	return b
})

// systemName is the operating system of the host with what runs the programs.
var systemName = sync.OnceValue(func() string {
	s := "bacon on " + hostos.Name()
	if b := backend(); b != "" {
		n := backendNames[b]
		if n == "" {
			n = b
		}
		s += ", with " + n
	}
	return s
})

func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	cs := s.D.list()
	count := map[string]int{}
	for _, c := range cs {
		switch st := c.shownState(); st {
		case "running", "paused":
			count[st]++
		default:
			count["stopped"]++
		}
	}
	ims, _ := s.D.Store.Visible()
	host, _ := os.Hostname()
	rootDir := s.D.Store.Root
	if s.D.parent != nil { // as the container sees it
		host, rootDir = cmp.Or(s.D.parent.Config.Hostname, s.D.parent.ID[:12]), "/var/lib/docker"
	}
	reg := image.RegistrySettings()
	indexes := map[string]any{"docker.io": map[string]any{"Name": "docker.io", "Mirrors": notNilList(reg.Mirrors), "Secure": true, "Official": true}}
	cidrs := []string{}
	for _, e := range reg.Insecure {
		if _, err := netip.ParsePrefix(e); err == nil {
			cidrs = append(cidrs, e)
			continue
		}
		indexes[e] = map[string]any{"Name": e, "Mirrors": []string{}, "Secure": false, "Official": false}
	}
	writeJSON(w, 200, map[string]any{
		"ID": "bacon", "Containers": len(cs), "ContainersRunning": count["running"], "ContainersPaused": count["paused"],
		"ContainersStopped": count["stopped"], "Images": len(ims), "Driver": "bacon-layers",
		"DriverStatus": [][2]string{{"Backend", backend()}}, "MemoryLimit": true, "SwapLimit": false,
		"CpuCfsPeriod": true, "CpuCfsQuota": true, "CPUShares": false, "CPUSet": true, "PidsLimit": true,
		"IPv4Forwarding": true, "OomKillDisable": false,
		"Debug": false, "NFd": 0, "NGoroutines": runtime.NumGoroutine(),
		"SystemTime": time.Now().Format(time.RFC3339Nano), "LoggingDriver": "json-file",
		"CgroupDriver": "none", "CgroupVersion": "2", "NEventsListener": 0,
		"KernelVersion": "6.12.0-bacon", "OperatingSystem": systemName(),
		"OSVersion": "", "OSType": "linux", "Architecture": map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[image.Arch],
		"IndexServerAddress": "https://index.docker.io/v1/", "NCPU": runtime.NumCPU(),
		"MemTotal": hostos.TotalMemory(), "DockerRootDir": rootDir, "Name": host,
		"ServerVersion": Version, "Labels": []string{}, "ExperimentalBuild": false,
		"SecurityOptions": []string{}, "Runtimes": map[string]any{"bacon": map[string]string{"path": "bacon"}},
		"DefaultRuntime": "bacon", "Swarm": map[string]any{"LocalNodeState": "inactive"},
		"InitBinary":     "docker-init",
		"Plugins":        map[string]any{"Volume": []string{"local"}, "Network": []string{"bridge"}, "Log": []string{"json-file"}},
		"RegistryConfig": map[string]any{"IndexConfigs": indexes, "InsecureRegistryCIDRs": cidrs, "Mirrors": notNilList(reg.Mirrors)},
		"Warnings":       []string{},
	})
}

func notNilList(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}
