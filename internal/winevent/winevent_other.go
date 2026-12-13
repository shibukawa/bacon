//go:build !windows

package winevent

import "errors"

// Only Windows has the event log; elsewhere the events are dropped.

var ErrNotElevated = errors.New("administrator rights are required")

func ProcessStarted(c *Container, pid, parent int, uid uint32, exe string) {}

func ProcessExited(c *Container, pid int, exe string, code, signal int) {}

func APIRefused(pid uint32, addr, reason string) {}

func Install() error { return errors.ErrUnsupported }

func Uninstall() error { return errors.ErrUnsupported }

// ChannelName is the event log's name; there is none here.
const ChannelName = ""
