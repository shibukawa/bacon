//go:build !darwin

package container

import "runtime"

// defaultVCPUs is how many virtual processors a container has: as many as
// the host has CPUs, as a container of Docker sees. More would not run at
// once, and some backends make all of them at the start (a WHP partition,
// KVM on arm64, see newKVMMachine), each with its pages and, with KVM, a
// vCPU file and its kvm_run mapping. Threads beyond them take turns
// (vpPool).
func defaultVCPUs() uint32 { return uint32(runtime.NumCPU()) }
