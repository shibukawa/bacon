package hostos

import (
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// Memory returns the physical memory of the machine in bytes, or 0.
func Memory() uint64 {
	var ms struct {
		Length, MemoryLoad                     uint32
		TotalPhys, AvailPhys                   uint64
		TotalPageFile, AvailPageFile           uint64
		TotalVirtual, AvailVirtual, AvailExtra uint64
	}
	ms.Length = uint32(unsafe.Sizeof(ms))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r == 0 {
		return 0
	}
	return ms.TotalPhys
}

// OSName returns the name and version of the host system ("Windows 11 Pro
// 24H2 (build 26100.2605)"), and its version alone (the build).
func OSName() (name, version string) {
	v := windows.RtlGetVersion()
	version = fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	name = "Windows " + version
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		product, _, _ := k.GetStringValue("ProductName")
		disp, _, _ := k.GetStringValue("DisplayVersion")
		ubr, _, _ := k.GetIntegerValue("UBR")
		k.Close()
		if product != "" {
			// ProductName says Windows 10 on Windows 11 too.
			if rest, ok := strings.CutPrefix(product, "Windows 10"); ok && v.BuildNumber >= 22000 {
				product = "Windows 11" + rest
			}
			name = fmt.Sprintf("%s %s (build %d.%d)", product, disp, v.BuildNumber, ubr)
		}
	}
	return name, version
}
