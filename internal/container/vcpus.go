package container

import "runtime"

// defaultVCPUs is how many virtual processors a container has: as many as
// the host has CPUs, as a container of Docker sees. More would not run at
// once, and some backends make all of them at the start (a WHP partition,
// KVM on arm64, see newKVMMachine), each with its pages and, with KVM, a
// vCPU file and its kvm_run mapping. Threads beyond them take turns
// (vpPool).
func defaultVCPUs() uint32 { return uint32(runtime.NumCPU()) }

// androidVCPUs is how many Android has (at most: as many as the backend can
// make). Its thousand threads, most of them waiting, would take turns on as
// many VPs as CPUs all the time: each that wakes takes the VP of one that
// waits, which makes its vCPU again (Hypervisor.framework makes them as
// threads need them). That took most of the host's CPU. More VPs than CPUs
// do not run at once, and the host schedules them.
const androidVCPUs = 64
