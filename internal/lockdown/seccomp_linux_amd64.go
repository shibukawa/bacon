package lockdown

import "golang.org/x/sys/unix"

const (
	auditArch  = unix.AUDIT_ARCH_X86_64
	trapDenied = false
)

var deniedArch = []uint32{unix.SYS_IOPL, unix.SYS_IOPERM}

func installSigsys() error { return nil }
