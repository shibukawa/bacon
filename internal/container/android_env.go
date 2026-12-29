package container

import (
	"bytes"
	"strings"

	"github.com/shibukawa/bacon/internal/vfs"
)

// androidInitRC are the init scripts whose exports make init's environment:
// what every process that init starts inherits, adb shell's too.
var androidInitRC = []string{"/init.environ.rc", "/system/etc/init/hw/init.rc"}

// androidEnv is the environment that Android's init exports, for what runs
// in an Android container from outside (bacon exec, as adb shell): the
// export commands of its scripts, and the files of their load_exports
// (/data/system/environ/classpath, which derive_classpath writes at boot,
// has BOOTCLASSPATH and DEX2OATBOOTCLASSPATH, without which ART does not
// start: app_process for uiautomator, monkey, am instrument). A file that
// is not there yet (before the boot made it) adds nothing.
func (c *Container) androidEnv() []string {
	var env, loads []string
	for _, p := range androidInitRC {
		for _, f := range c.rcCommands(p) {
			switch {
			case len(f) == 3 && f[0] == "export":
				env = append(env, f[1]+"="+f[2])
			case len(f) == 2 && f[0] == "load_exports":
				loads = append(loads, f[1])
			}
		}
	}
	for _, p := range loads {
		for _, f := range c.rcCommands(p) {
			if len(f) == 3 && f[0] == "export" {
				env = append(env, f[1]+"="+f[2])
			}
		}
	}
	return env
}

// rcCommands are the lines of an init script in the running container, as
// fields, without comments.
func (c *Container) rcCommands(p string) [][]string {
	if c.K == nil {
		return nil
	}
	w := vfs.Walker{Root: c.K.Root}
	n, err := w.Lookup(c.K.Root, p, true)
	if err != nil || !n.IsReg() || n.Data == nil {
		return nil
	}
	b := make([]byte, n.Size())
	n.Data.ReadAt(b, 0)
	var out [][]string
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 0 && !strings.HasPrefix(f[0], "#") {
			out = append(out, f)
		}
	}
	return out
}

// androidScript reports whether exe is a file that execve would refuse
// with ENOEXEC: executable, neither ELF nor a #! script.
func (c *Container) androidScript(exe string) bool {
	if c.K == nil {
		return false
	}
	w := vfs.Walker{Root: c.K.Root}
	n, err := w.Lookup(c.K.Root, exe, true)
	if err != nil || !n.IsReg() || n.Mode&0o111 == 0 || n.Data == nil {
		return false
	}
	var hdr [4]byte
	k, _ := n.Data.ReadAt(hdr[:], 0)
	b := hdr[:k]
	return !bytes.HasPrefix(b, []byte("\x7fELF")) && !bytes.HasPrefix(b, []byte("#!"))
}
