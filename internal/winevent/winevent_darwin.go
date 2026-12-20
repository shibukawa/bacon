package winevent

// On macOS the events go to the unified log, subsystem Subsystem: Console,
// "log stream" and "log show" see them. Process events are of the level
// info, which macOS keeps only in memory, and only while someone streams
// them, until "bacon install events" (as root) has it keep them on disk.
// A refused connection is of the default level, which is always kept.
//
// os_log is a macro of the C compiler: it packs the arguments into a buffer
// and passes _os_log_impl the format string by address. bacon builds the
// buffer itself (one string, public) and calls _os_log_impl through purego.
// What reads the log finds the format string by that address in the image it
// is in, in its __TEXT; Go keeps its strings elsewhere. So the format is a
// "%{public}s" that a system library has in its __TEXT,__oslogstring
// section, and the event comes as from that library. Without one, the
// events are dropped.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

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

// Values of os_log_type_t.
const (
	typeDefault = 0x00
	typeInfo    = 0x01
)

// ProcessStarted reports that a Linux process began to run a program. The
// arguments are left out because they may contain passwords.
func ProcessStarted(c *Container, pid, parent int, uid uint32, exe string) {
	if l := logger(); l.enabled(typeInfo) {
		l.write(typeInfo, fmt.Sprintf("Container %s (%s) started %s. Container ID: %s, Linux process ID: %d, parent process ID: %d, user ID: %d",
			printable(c.Name), printable(c.Image), printable(exe), printable(c.ID), pid, parent, uid))
	}
}

// ProcessExited reports the end of a Linux process. signal is 0 unless one
// killed it.
func ProcessExited(c *Container, pid int, exe string, code, signal int) {
	if l := logger(); l.enabled(typeInfo) {
		l.write(typeInfo, fmt.Sprintf("%s of container %s (%s) ended with exit code %d, signal %d. Container ID: %s, Linux process ID: %d",
			printable(exe), printable(c.Name), printable(c.Image), code, signal, printable(c.ID), pid))
	}
}

// APIRefused reports a connection to the Docker Engine API that was dropped.
// pid is the macOS process that made it, 0 if unknown.
func APIRefused(pid uint32, addr, reason string) {
	if l := logger(); l.enabled(typeDefault) {
		l.write(typeDefault, fmt.Sprintf("Refused a connection to the Docker Engine API from %s: %s. macOS process ID: %d",
			printable(addr), printable(reason), pid))
	}
}

type osLog struct {
	log, dso, format uintptr
	impl             uintptr
	typeEnabled      func(log uintptr, typ uint8) bool
}

// logger returns the subsystem's log, or nil if it cannot be written.
var logger = sync.OnceValue(func() *osLog {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil
	}
	sym := func(name string) uintptr {
		p, _ := purego.Dlsym(lib, name)
		return p
	}
	l := &osLog{impl: sym("_os_log_impl")}
	create, enabled := sym("os_log_create"), sym("os_log_type_enabled")
	if l.impl == 0 || create == 0 || enabled == 0 {
		return nil
	}
	if l.dso, l.format = publicString(lib); l.format == 0 {
		return nil
	}
	purego.RegisterFunc(&l.typeEnabled, enabled)
	sub, cat := []byte(Subsystem+"\x00"), []byte("containers\x00")
	l.log, _, _ = purego.SyscallN(create, uintptr(unsafe.Pointer(&sub[0])), uintptr(unsafe.Pointer(&cat[0])))
	if l.log == 0 {
		return nil
	}
	return l
})

// publicString finds "%{public}s" in the __TEXT,__oslogstring section of a
// loaded image, and returns the image's header and the string's address.
func publicString(lib uintptr) (dso, format uintptr) {
	var count func() uint32
	var header func(i uint32) uintptr
	var section func(hdr uintptr, seg, sect string, size *uint64) unsafe.Pointer
	for _, f := range []struct {
		fn   any
		name string
	}{{&count, "_dyld_image_count"}, {&header, "_dyld_get_image_header"}, {&section, "getsectiondata"}} {
		p, err := purego.Dlsym(lib, f.name)
		if err != nil {
			return 0, 0
		}
		purego.RegisterFunc(f.fn, p)
	}
	want := []byte("\x00%{public}s\x00")
	for i := range count() {
		h := header(i)
		var n uint64
		p := section(h, "__TEXT", "__oslogstring", &n)
		if p == nil || n == 0 {
			continue
		}
		if j := bytes.Index(unsafe.Slice((*byte)(p), n), want); j >= 0 {
			return h, uintptr(p) + uintptr(j) + 1
		}
	}
	return 0, 0
}

func (l *osLog) enabled(typ uint8) bool { return l != nil && l.typeEnabled(l.log, typ) }

// write logs msg as the format's one argument: a public string.
func (l *osLog) write(typ uint8, msg string) {
	s := append([]byte(msg), 0)
	// The buffer of os_log: a summary (has non-scalar items), the number of
	// items, then each: a descriptor (string, public), its size, the pointer.
	var buf [12]byte
	buf[0], buf[1] = 0x02, 1
	buf[2], buf[3] = 0x22, 8
	*(*uintptr)(unsafe.Pointer(&buf[4])) = uintptr(unsafe.Pointer(&s[0]))
	purego.SyscallN(l.impl, l.dso, l.log, uintptr(typ), l.format, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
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
