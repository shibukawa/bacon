package main

import (
	"os/exec"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type memoryStatusEx struct {
	length, memoryLoad                  uint32
	totalPhys, availPhys                uint64
	totalPageFile, availPageFile        uint64
	totalVirtual, availVirtual, availEx uint64
}

var globalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

func memoryStatus() memoryStatusEx {
	var m memoryStatusEx
	m.length = uint32(unsafe.Sizeof(m))
	globalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m)))
	return m
}

func memoryInUse() uint64 { m := memoryStatus(); return m.totalPhys - m.availPhys }
func totalMemory() uint64 { return memoryStatus().totalPhys }

func cpuName() string {
	b, _ := exec.Command("powershell", "-NoProfile", "-Command", "(Get-CimInstance Win32_Processor).Name").Output()
	if s := strings.TrimSpace(string(b)); s != "" {
		return s
	}
	return cpuFallback()
}
