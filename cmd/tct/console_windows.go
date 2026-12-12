//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
	procSetCP          = kernel32.NewProc("SetConsoleOutputCP")
	procSetInCP        = kernel32.NewProc("SetConsoleCP")
)

// enableVTOutput turns on ANSI escape processing for the console.
func enableVTOutput() {
	const enableVirtualTerminalProcessing = 0x4
	h := os.Stdout.Fd()
	var mode uint32
	if r, _, _ := procGetConsoleMode.Call(h, uintptr(unsafe.Pointer(&mode))); r != 0 {
		procSetConsoleMode.Call(h, uintptr(mode|enableVirtualTerminalProcessing))
	}
	procSetCP.Call(65001)
	procSetInCP.Call(65001)
}
