package lockdown

import (
	"fmt"

	"golang.org/x/sys/unix"
)

const (
	auditArch  = unix.AUDIT_ARCH_AARCH64
	trapDenied = true
)

var deniedArch []uint32

// sigsysHandlers returns the addresses of sigsysHandler and of what it
// returns to.
func sigsysHandlers() (handler, restorer uintptr)

// installSigsys has system calls that the filter traps fail with EPERM rather than end the process. A stub does not have the
// handler: it loses it as it starts, and bacon, its tracer, gets the signal.
func installSigsys() error {
	h, r := sigsysHandlers()
	if err := setAction(unix.SIGSYS, &sigaction{handler: h, flags: saSiginfo | saRestorer | saOnStack | saRestart, restorer: r}, nil); err != nil {
		return fmt.Errorf("rt_sigaction: %w", err)
	}
	return nil
}
