//go:build cgo

package winevent

/*
#include <os/log.h>
#include <stdlib.h>

// The messages are those of Windows' event log (manifest_windows.go). The
// container chooses the file names; nothing of the container is a secret
// for the user who reads the log, so all is public (not "<private>").

static os_log_t bacon_log(void) {
	static os_log_t log;
	static dispatch_once_t once;
	dispatch_once(&once, ^{ log = os_log_create("io.github.shibukawa.bacon", "containers"); });
	return log;
}

static int bacon_info_enabled(void) { return os_log_info_enabled(bacon_log()); }

static void bacon_started(const char *name, const char *id, const char *image, unsigned pid, unsigned ppid, unsigned uid, const char *exe) {
	os_log_info(bacon_log(), "Container %{public}s (%{public}s) started %{public}s. Container ID: %{public}s, Linux process ID: %u, parent process ID: %u, user ID: %u",
		name, image, exe, id, pid, ppid, uid);
}

static void bacon_exited(const char *name, const char *id, const char *image, unsigned pid, const char *exe, unsigned code, unsigned sig) {
	os_log_info(bacon_log(), "%{public}s of container %{public}s (%{public}s) ended with exit code %u, signal %u. Container ID: %{public}s, Linux process ID: %u",
		exe, name, image, code, sig, id, pid);
}

static void bacon_refused(unsigned pid, const char *addr, const char *reason) {
	os_log(bacon_log(), "Refused a connection to the Docker Engine API from %{public}s: %{public}s. macOS process ID: %u",
		addr, reason, pid);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unsafe"
)

// On macOS the events go to the unified log, subsystem Subsystem: Console,
// "log stream" and "log show" see them. Process events are of the level
// info, which macOS keeps only in memory, and only while someone streams
// them, until "bacon install events" (as root) has it keep them on disk.
// A refused connection is of the default level, which is always kept.

// Subsystem is the unified log's subsystem of the events.
const Subsystem = "io.github.shibukawa.bacon"

// ChannelName is what to select the events by in "log show --predicate".
const ChannelName = "subsystem == \"" + Subsystem + "\""

// Reading says where the events are, for bacon install events to print.
const Reading = "The unified log now keeps what containers do. See it in Console, or with:\n" +
	"log show --info --predicate '" + ChannelName + "'"

// Open does nothing here: the unified log needs nothing opened before a
// container's process confines itself.
func Open(root string) {}

var ErrNotElevated = errors.New("root is required")

// ProcessStarted reports that a Linux process began to run a program. The
// arguments are left out because they may contain passwords.
func ProcessStarted(c *Container, pid, parent int, uid uint32, exe string) {
	if C.bacon_info_enabled() == 0 {
		return
	}
	s := cstrings(c.Name, c.ID, c.Image, exe)
	defer s.free()
	C.bacon_started(s[0], s[1], s[2], C.unsigned(pid), C.unsigned(parent), C.unsigned(uid), s[3])
}

// ProcessExited reports the end of a Linux process. signal is 0 unless one
// killed it.
func ProcessExited(c *Container, pid int, exe string, code, signal int) {
	if C.bacon_info_enabled() == 0 {
		return
	}
	s := cstrings(c.Name, c.ID, c.Image, exe)
	defer s.free()
	C.bacon_exited(s[0], s[1], s[2], C.unsigned(pid), s[3], C.unsigned(code), C.unsigned(signal))
}

// APIRefused reports a connection to the Docker Engine API that was dropped.
// pid is the macOS process that made it, 0 if unknown.
func APIRefused(pid uint32, addr, reason string) {
	s := cstrings(addr, reason)
	defer s.free()
	C.bacon_refused(C.unsigned(pid), s[0], s[1])
}

type cstrs []*C.char

func cstrings(v ...string) cstrs {
	s := make(cstrs, len(v))
	for i, x := range v {
		s[i] = C.CString(printable(x))
	}
	return s
}

func (s cstrs) free() {
	for _, p := range s {
		C.free(unsafe.Pointer(p))
	}
}

// Install has the unified log keep the process events on disk, as it does
// with those of the default level. It lasts until Uninstall.
func Install() error { return logConfig("--mode", "level:info,persist:info") }

// Uninstall gives the subsystem the log's default settings again.
func Uninstall() error { return logConfig("--reset") }

func logConfig(args ...string) error {
	if os.Geteuid() != 0 {
		return ErrNotElevated
	}
	args = append([]string{"config", "--subsystem", Subsystem}, args...)
	if out, err := exec.Command("/usr/bin/log", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("log %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
