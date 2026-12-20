//go:build !linux && !darwin && !windows

package main

func memoryInUse() uint64 { return 0 }
func totalMemory() uint64 { return 0 }
func cpuName() string     { return cpuFallback() }
