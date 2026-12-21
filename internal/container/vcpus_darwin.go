package container

// defaultVCPUs is 64 on macOS, where virtual processors are made when
// threads first need them, so that a generous number costs little. With as
// many as the host has CPUs, threads take turns on them much more often,
// and the stub backend (a Mac without Hypervisor.framework, like the CI's)
// then lost a stub thread: "wait for the stub: suspend: (ipc/send) invalid
// destination port" in TestFastSyscalls.
func defaultVCPUs() uint32 { return 64 }
