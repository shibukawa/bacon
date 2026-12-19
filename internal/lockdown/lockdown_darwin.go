package lockdown

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/shibukawa/bacon/internal/cfunc"
)

// Status is what Apply could put in place.
type Status struct {
	Sandbox bool // the Seatbelt profile
}

func (s Status) String() string {
	if s.Sandbox {
		return "Seatbelt sandbox"
	}
	return "not confined"
}

var (
	sandboxInit      = cfunc.New("", "sandbox_init") // int sandbox_init(const char *profile, uint64_t flags, char **errorbuf)
	sandboxFreeError = cfunc.New("", "sandbox_free_error")
)

// system is what every macOS process reads after it started: the system's
// libraries and frameworks (dlopen of CoreAudio, VideoToolbox, Metal and the
// like, which load more of them as they go), the audio plug-ins that Core
// Audio loads into the process, time zones, and the host's names (/etc links
// to /private/etc, /etc/resolv.conf on to /private/var/run).
var system = []string{
	"/System", "/usr/lib", "/usr/share", "/Library/Apple", "/Library/Audio/Plug-Ins",
	"/Library/Preferences", "/private/var/db/timezone", "/private/var/db/dyld",
	"/private/etc", "/private/var/run/resolv.conf",
	"/dev",
}

// stubSystem is what a stub reads as it starts: libSystem and dyld's cache.
var stubSystem = []string{"/System", "/usr/lib", "/private/var/db/dyld"}

// systemSockets are the Unix sockets of system services that libSystem
// itself talks to: the resolver and the log.
var systemSockets = []string{"/private/var/run/mDNSResponder", "/private/var/run/syslog"}

// systemDevices are written by every process.
var systemDevices = []string{"/dev/null", "/dev/zero", "/dev/random", "/dev/urandom", "/dev/dtracehelper"}

// Apply confines the process with p by a Seatbelt profile (sandbox_init).
// It cannot be undone, and the processes that it starts inherit it.
//
// The profile denies what Landlock denies on Linux and allows the rest:
// reading and writing files outside p (and the system's own files), starting
// programs other than p.Programs, connecting to Unix sockets outside
// p.Sockets, and signals to processes outside the sandbox. Looking at files
// (stat) stays allowed, as with Landlock. Mach services, IOKit and the network
// are not limited: Hypervisor.framework, Core Audio, Metal and the stub
// backend's task ports need them, and the network is the container's.
func Apply(p Policy) (Status, error) {
	prof := profile(p)
	cprof, err := syscall.BytePtrFromString(prof)
	if err != nil {
		return Status{}, fmt.Errorf("lockdown: %w", err)
	}
	if _, err := sandboxInit.Find(); err != nil {
		return Status{}, fmt.Errorf("lockdown: %w", err)
	}
	var ebuf *byte
	r, _ := sandboxInit.Call(uintptr(unsafe.Pointer(cprof)), 0, uintptr(unsafe.Pointer(&ebuf)))
	if int32(r) != 0 {
		msg := "sandbox_init failed"
		if ebuf != nil {
			msg = cString(ebuf)
			sandboxFreeError.Call(uintptr(unsafe.Pointer(ebuf)))
		}
		return Status{}, fmt.Errorf("lockdown: Seatbelt: %s", msg)
	}
	return Status{Sandbox: true}, nil
}

var confstr = cfunc.New("", "confstr") // size_t confstr(int name, char *buf, size_t len)

// UserCacheDir is the user's cache directory of the system
// (DARWIN_USER_CACHE_DIR, in /var/folders), or "".
func UserCacheDir() string {
	const csDarwinUserCacheDir = 65538
	var buf [1024]byte
	n, _ := confstr.Call(csDarwinUserCacheDir, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 || n > uintptr(len(buf)) {
		return ""
	}
	return string(buf[:n-1])
}

func cString(p *byte) string {
	var b []byte
	for q := unsafe.Pointer(p); *(*byte)(q) != 0; q = unsafe.Add(q, 1) {
		b = append(b, *(*byte)(q))
	}
	return string(b)
}

// profile is the Seatbelt profile (SBPL) for p. Seatbelt sees the real
// paths, so links (/tmp, /var, /etc) are followed first.
func profile(p Policy) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	b.WriteString("(deny file-read* file-write* file-link file-clone file-mknod)\n")
	// dyld reads the root directory to find the shared cache.
	b.WriteString("(allow file-read-metadata)\n(allow file-read* (literal \"/\"))\n")
	rule := func(ops, filter string, paths []string) {
		var fs []string
		for _, path := range paths {
			for _, r := range realPaths(path) {
				fs = append(fs, fmt.Sprintf("(%s %s)", filter, quote(r)))
			}
		}
		if len(fs) > 0 {
			fmt.Fprintf(&b, "(allow %s\n  %s)\n", ops, strings.Join(fs, "\n  "))
		}
	}
	progs := append(append([]string{}, p.Programs...), p.Stubs...)
	rule("file-read*", "subpath", append(append(append([]string{}, system...), p.Read...), progs...))
	rule("file-read* file-write* file-link file-clone", "subpath", p.Write)
	rule("file-read* file-write-data file-ioctl", "literal", append(append([]string{}, systemDevices...), p.Devices...))
	b.WriteString("(deny process-exec*)\n")
	rule("process-exec*", "literal", progs)
	b.WriteString("(deny network-outbound (remote unix-socket))\n")
	var socks []string
	for _, s := range append(append([]string{}, systemSockets...), p.Sockets...) {
		for _, r := range realPaths(s) {
			socks = append(socks, fmt.Sprintf("(remote unix-socket (path-literal %s))", quote(r)))
		}
	}
	if len(socks) > 0 {
		fmt.Fprintf(&b, "(allow network-outbound\n  %s)\n", strings.Join(socks, "\n  "))
	}
	b.WriteString("(deny signal)\n(allow signal (target same-sandbox))\n")
	// A stub cannot put itself in a sandbox of its own inside this one
	// (sandbox_init fails), so it gets one here, by its path: what dyld
	// needs to start it, and nothing more. Its threads only send to the
	// ports that they hold, wait and set their TLS register, which need no
	// rights; bacon does the rest from outside through its task port.
	for _, s := range p.Stubs {
		for _, r := range realPaths(s) {
			proc := fmt.Sprintf("(process-path %s)", quote(r))
			// The operations that have rules above, and the rest.
			fmt.Fprintf(&b, "(deny default %s)\n", proc)
			fmt.Fprintf(&b, "(deny file-read* file-write* file-link file-clone file-mknod file-ioctl process-exec* network* signal %s)\n", proc)
			// What libSystem looks at as it starts (the system's version
			// and the like); dyld's DTrace helper may stay shut quietly.
			fmt.Fprintf(&b, "(allow file-read-metadata sysctl-read %s)\n", proc)
			fmt.Fprintf(&b, "(deny file-read* file-write* (require-all %s (literal \"/dev/dtracehelper\")) (with no-report))\n", proc)
			fmt.Fprintf(&b, "(allow file-read* file-map-executable (require-all %s (require-any (literal \"/\") (literal %s)", proc, quote(r))
			for _, d := range stubSystem {
				fmt.Fprintf(&b, " (subpath %s)", quote(d))
			}
			b.WriteString(")))\n")
		}
	}
	return b.String()
}

// realPaths is path, absolute, with its links followed; and as given if
// that differs (a link that does not lead anywhere yet).
func realPaths(path string) []string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	r, err := filepath.EvalSymlinks(path)
	if err != nil {
		// A file that is yet to be made: follow the links of its directory.
		if d, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			r = filepath.Join(d, filepath.Base(path))
		} else {
			r = path
		}
	}
	if r != path {
		if _, err := os.Lstat(path); err == nil {
			return []string{r, path}
		}
	}
	return []string{r}
}

// quote makes s an SBPL string.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
