//go:build !windows

package main

// enableVTOutput turns on ANSI escape processing for the console; Unix
// terminals always have it.
func enableVTOutput() {}
