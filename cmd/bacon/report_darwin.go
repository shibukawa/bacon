package main

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/virgl"
)

func host(root string) hostReport {
	var h hostReport
	h.OS = "macOS"
	if v, err := unix.Sysctl("kern.osproductversion"); err == nil {
		h.OS += " " + v
	}
	if v, err := unix.Sysctl("kern.osversion"); err == nil {
		h.OS += " (" + v + ")"
	}
	var u unix.Utsname
	if unix.Uname(&u) == nil {
		h.Kernel = "Darwin " + unix.ByteSliceToString(u.Release[:]) + " " + unix.ByteSliceToString(u.Machine[:])
	}
	h.CPU, _ = unix.Sysctl("machdep.cpu.brand_string")
	h.MemTotal, _ = unix.SysctlUint64("hw.memsize")
	if v, err := unix.SysctlUint32("kern.hv_vmm_present"); err == nil {
		h.Virtualized = map[bool]string{true: "yes", false: "no"}[v != 0]
	}
	if v, err := unix.SysctlUint32("kern.hv_support"); err == nil {
		h.Hypervisor = append(h.Hypervisor, kv{"kern.hv_support", map[bool]string{true: "1 (Hypervisor.framework supported)", false: "0 (not supported)"}[v != 0]})
	}
	if v, err := unix.SysctlUint32("hw.optional.arm.FEAT_SME"); err == nil && v != 0 {
		h.CPUFlags = append(h.CPUFlags, "sme")
	}

	// vm sets BACON_STUB when bacon-stub is next to bacon.
	h.Components = append(h.Components, kv{"bacon-stub", fileState(os.Getenv("BACON_STUB"))}, diskFree(root))
	if p, err := virgl.Locate(); err != nil {
		h.Components = append(h.Components, kv{"virglrenderer (GPU)", err.Error()})
	} else {
		h.Components = append(h.Components, kv{"virglrenderer (GPU)", p})
	}
	return h
}
