// Package winevent reports what happens in containers to the log of the
// system: Windows' event log, so that Event Viewer, Get-WinEvent and log
// collectors can see it, on Linux the systemd journal (journalctl), and on
// macOS the unified log (Console, log show).
// Elsewhere the events are dropped.
package winevent
