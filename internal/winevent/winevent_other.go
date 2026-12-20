//go:build !windows && !linux && !(darwin && cgo)

package winevent

import "errors"

// Only Windows, Linux and macOS (with cgo) have a log for the events;
// elsewhere they are dropped.

var ErrNotElevated = errors.New("administrator rights are required")

func ProcessStarted(c *Container, pid, parent int, uid uint32, exe string) {}

func ProcessExited(c *Container, pid int, exe string, code, signal int) {}

func APIRefused(pid uint32, addr, reason string) {}

func Install() error { return errors.ErrUnsupported }

func Uninstall() error { return errors.ErrUnsupported }

func Open(root string) {}

// Reading says where the events are; there is no such place here.
const Reading = ""
