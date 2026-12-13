//go:build windows

// Package winevent reports what happens in containers to Windows' event log,
// so that Event Viewer, Get-WinEvent and log collectors can see it.
//
// Events go through ETW: writing one is a system call that copies it into a
// kernel buffer, and while nobody listens it costs a memory read. The event
// log listens once an administrator ran "tct events install", which registers
// the definitions in this package (see install.go).
package winevent

import (
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Container names the container an event is about.
type Container struct {
	Name  string
	ID    string
	Image string
}

// ProcessStarted reports that a Linux process began to run a program. The
// arguments are left out because they may contain passwords.
func ProcessStarted(c *Container, pid, parent int, uid uint32, exe string) {
	if enabled(evProcessStarted) {
		write(evProcessStarted, c.Name, c.ID, c.Image, uint32(pid), uint32(parent), uid, exe)
	}
}

// ProcessExited reports the end of a Linux process. signal is 0 unless one
// killed it.
func ProcessExited(c *Container, pid int, exe string, code, signal int) {
	if enabled(evProcessExited) {
		write(evProcessExited, c.Name, c.ID, c.Image, uint32(pid), exe, uint32(code), uint32(signal))
	}
}

// APIRefused reports a connection to the Docker Engine API that was dropped.
// pid is the Windows process that made it, 0 if unknown.
func APIRefused(pid uint32, addr, reason string) {
	if enabled(evAPIRefused) {
		write(evAPIRefused, pid, addr, reason)
	}
}

var (
	advapi32                 = windows.NewLazySystemDLL("advapi32.dll")
	procEventRegister        = advapi32.NewProc("EventRegister")
	procEventProviderEnabled = advapi32.NewProc("EventProviderEnabled")
	procEventWrite           = advapi32.NewProc("EventWrite")
)

// provider returns the registration of this process, or 0 if that failed.
// It lasts until the process ends.
var provider = sync.OnceValue(func() uint64 {
	for _, p := range []*windows.LazyProc{procEventRegister, procEventProviderEnabled, procEventWrite} {
		if p.Find() != nil {
			return 0
		}
	}
	var h uint64
	if r, _, _ := procEventRegister.Call(uintptr(unsafe.Pointer(&providerGUID)), 0, 0, uintptr(unsafe.Pointer(&h))); r != 0 {
		return 0
	}
	return h
})

// descriptor is an EVENT_DESCRIPTOR.
type descriptor struct {
	id      uint16
	version uint8
	channel uint8
	level   uint8
	opcode  uint8
	task    uint16
	keyword uint64
}

// dataDescriptor is an EVENT_DATA_DESCRIPTOR.
type dataDescriptor struct {
	ptr  unsafe.Pointer
	size uint32
	_    uint32
}

func enabled(e *event) bool {
	h := provider()
	if h == 0 {
		return false
	}
	r, _, _ := syscall.SyscallN(procEventProviderEnabled.Addr(), uintptr(h), uintptr(e.level), uintptr(channelKeyword))
	return byte(r) != 0
}

// write sends an event with a value for each field. Losing one, for example
// because the buffers are full, does not affect the container.
func write(e *event, values ...any) uint32 {
	d := descriptor{id: e.id, channel: channelValue, level: e.level, keyword: channelKeyword}
	data := make([]dataDescriptor, len(values))
	for i, v := range values {
		switch v := v.(type) {
		case uint32:
			data[i] = dataDescriptor{ptr: unsafe.Pointer(&v), size: 4}
		case string:
			s := windows.StringToUTF16(printable(v))
			data[i] = dataDescriptor{ptr: unsafe.Pointer(&s[0]), size: uint32(len(s) * 2)}
		}
	}
	r, _, _ := syscall.SyscallN(procEventWrite.Addr(), uintptr(provider()), uintptr(unsafe.Pointer(&d)),
		uintptr(len(data)), uintptr(unsafe.Pointer(&data[0])))
	return uint32(r)
}

// printable keeps containers, which choose the names of their files, from
// faking further lines in the text of an event or making it too long.
func printable(s string) string {
	const limit = 1024
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}
