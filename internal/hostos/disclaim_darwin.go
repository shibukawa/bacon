package hostos

import (
	"os"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Disclaim makes the process responsible for itself, as macOS has it: the
// cameras and the microphone are then allowed to it, by its own
// Info.plist, and System Settings lists it as itself, not as the app that
// started bacon (a terminal, an editor's agent) whose plist may not ask for
// them. The process runs itself again in its place (posix_spawn with
// POSIX_SPAWN_SETEXEC and responsibility_spawnattrs_setdisclaim): the same
// process ID and descriptors. It returns if that cannot be done, or once
// done.
func Disclaim() {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return
	}
	sym := func(name string) bool { _, err := purego.Dlsym(lib, name); return err == nil }
	if !sym("responsibility_get_pid_responsible_for_pid") || !sym("responsibility_spawnattrs_setdisclaim") {
		return
	}
	var responsibleFor func(pid int32) int32
	purego.RegisterLibFunc(&responsibleFor, lib, "responsibility_get_pid_responsible_for_pid")
	me := int32(os.Getpid())
	if r := responsibleFor(me); r == me || r <= 0 {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	var attrInit func(attr unsafe.Pointer) int32
	var setFlags func(attr unsafe.Pointer, flags int16) int32
	var disclaim func(attr unsafe.Pointer, on int32) int32
	var spawn func(pid *int32, path *byte, actions, attr unsafe.Pointer, argv, envp **byte) int32
	purego.RegisterLibFunc(&attrInit, lib, "posix_spawnattr_init")
	purego.RegisterLibFunc(&setFlags, lib, "posix_spawnattr_setflags")
	purego.RegisterLibFunc(&disclaim, lib, "responsibility_spawnattrs_setdisclaim")
	purego.RegisterLibFunc(&spawn, lib, "posix_spawn")
	var attr uintptr     // posix_spawnattr_t, a pointer
	const setExec = 0x40 // POSIX_SPAWN_SETEXEC
	if attrInit(unsafe.Pointer(&attr)) != 0 || setFlags(unsafe.Pointer(&attr), setExec) != 0 || disclaim(unsafe.Pointer(&attr), 1) != 0 {
		return
	}
	argv, err := cStrings(append([]string{exe}, os.Args[1:]...))
	if err != nil {
		return
	}
	envp, err := cStrings(os.Environ())
	if err != nil {
		return
	}
	path, _ := syscall.BytePtrFromString(exe)
	var pid int32
	spawn(&pid, path, nil, unsafe.Pointer(&attr), &argv[0], &envp[0]) // returns only if it failed
}

func cStrings(ss []string) ([]*byte, error) {
	out := make([]*byte, 0, len(ss)+1)
	for _, s := range ss {
		b, err := syscall.BytePtrFromString(s)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return append(out, nil), nil
}
