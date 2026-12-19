package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

func host(root string) hostReport {
	var h hostReport
	v := windows.RtlGetVersion()
	h.OS = fmt.Sprintf("Windows %d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		name, _, _ := k.GetStringValue("ProductName")
		disp, _, _ := k.GetStringValue("DisplayVersion")
		ubr, _, _ := k.GetIntegerValue("UBR")
		k.Close()
		if name != "" {
			// ProductName says Windows 10 on Windows 11 too; the build tells.
			h.OS = fmt.Sprintf("%s %s (build %d.%d)", name, disp, v.BuildNumber, ubr)
		}
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE); err == nil {
		h.CPU, _, _ = k.GetStringValue("ProcessorNameString")
		k.Close()
	}
	var ms struct {
		Length, MemoryLoad                     uint32
		TotalPhys, AvailPhys                   uint64
		TotalPageFile, AvailPageFile           uint64
		TotalVirtual, AvailVirtual, AvailExtra uint64
	}
	ms.Length = uint32(unsafe.Sizeof(ms))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r != 0 {
		h.MemTotal, h.MemFree = ms.TotalPhys, ms.AvailPhys
	}

	dll := filepath.Join(os.Getenv("SystemRoot"), "System32", "WinHvPlatform.dll")
	if _, err := os.Stat(dll); err != nil {
		h.Hypervisor = append(h.Hypervisor, kv{"WinHvPlatform.dll", "not found: turn on the \"Windows Hypervisor Platform\" feature"})
	} else {
		h.Hypervisor = append(h.Hypervisor, kv{"WinHvPlatform.dll", dll})
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\DeviceGuard`, registry.QUERY_VALUE); err == nil {
		if vbs, _, err := k.GetIntegerValue("EnableVirtualizationBasedSecurity"); err == nil {
			h.Hypervisor = append(h.Hypervisor, kv{"VBS", fmt.Sprint(vbs)})
		}
		k.Close()
	}

	h.Components = append(h.Components, diskFree(root))
	return h
}

// diskFree says how much room there is where bacon keeps images.
func diskFree(root string) kv {
	p, err := syscall.UTF16PtrFromString(existingParent(root))
	if err != nil {
		return kv{"Disk free", err.Error()}
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return kv{"Disk free", err.Error()}
	}
	return kv{"Disk free", gib(free) + " at " + root}
}
