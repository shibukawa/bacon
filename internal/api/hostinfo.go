package api

import (
	"fmt"
	"sync"

	"github.com/shibukawa/bacon/internal/hostos"
	"github.com/shibukawa/bacon/internal/vm"
)

// What GET /info says about the machine.

// kernelRelease is the Linux release that containers see (uname -r).
const kernelRelease = "6.12.0-bacon"

// backendNames describe the backends of package vm.
var backendNames = map[string]string{
	"hvf":     "Hypervisor.framework",
	"stub":    "stub processes, without a hypervisor",
	"interp":  "interpreter",
	"kvm":     "KVM",
	"systrap": "systrap (seccomp)",
	"ptrace":  "ptrace",
	"whp":     "Windows Hypervisor Platform",
}

// backend names what runs the guest code of containers, found by creating a
// small machine once, as bacon serve's containers do.
var backend = sync.OnceValue(func() string {
	b, err := vm.Selected()
	if err != nil {
		return "no usable backend: " + err.Error()
	}
	if d := backendNames[b]; d != "" {
		return b + ": " + d
	}
	return b
})

// operatingSystem is OperatingSystem of GET /info, and OSVersion.
func operatingSystem() (string, string) {
	name, version := hostos.OSName()
	return fmt.Sprintf("bacon (Linux system calls on %s, %s)", name, backend()), version
}

// memTotal is MemTotal of GET /info: the memory of the host, which the
// virtual machines of containers share. Each has 2 GiB without docker run
// -m (see Ctr.spec).
func memTotal() uint64 { return hostos.Memory() }
