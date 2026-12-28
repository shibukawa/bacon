//go:build !windows

package container

func hostTimeZone() string { return unixTimeZone() }
