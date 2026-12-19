//go:build amd64 || arm64

package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/shibukawa/bacon/internal/lockdown"
)

// confine confines this process, and those it will start, to the GPUs and
// their drivers (package lockdown): no files of the user, nothing to write,
// no network. BACON_LOCKDOWN is as for the container's process.
func confine(lib string) error {
	if lockdown.Disabled() {
		return nil
	}
	st, err := lockdown.Apply(policy(lib))
	if err == nil && st.Landlock == 0 {
		err = errors.New("the kernel has no Landlock")
	}
	if err != nil {
		if lockdown.Required() {
			return fmt.Errorf("lockdown: %w", err)
		}
		fmt.Fprintf(os.Stderr, "bacon: the GPU helper is not confined fully (%v)\n", err)
	}
	return nil
}

func policy(lib string) lockdown.Policy {
	// The drivers are libraries, and the render server is a program, in one
	// of these.
	programs := []string{"/lib", "/lib64", "/usr/lib", "/usr/lib64", "/usr/libexec", "/usr/local/lib", "/usr/local/libexec",
		"/run/opengl-driver", "/nix/store"}
	if filepath.IsAbs(lib) {
		dir := filepath.Dir(lib)
		programs = append(programs, dir, filepath.Join(dir, "../libexec"), filepath.Join(dir, "../../libexec"))
	}
	if p := os.Getenv("RENDER_SERVER_EXEC_PATH"); p != "" {
		programs = append(programs, p)
	}
	p := lockdown.Policy{
		Read: []string{"/proc", "/sys", "/run/udev/data",
			"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d", "/etc/alternatives", "/etc/vulkan", "/etc/drirc", "/etc/OpenCL", "/etc/nvidia", "/etc/localtime",
			"/usr/share/vulkan", "/usr/local/share/vulkan", "/usr/share/drirc.d", "/usr/share/libdrm", "/usr/share/nvidia", "/usr/share/glvnd", "/usr/share/egl",
			"/usr/share/locale", "/usr/share/zoneinfo"},
		Devices: []string{"/dev/dri", "/dev/udmabuf", "/dev/dma_heap", "/dev/kfd", "/dev/null", "/dev/zero", "/dev/random", "/dev/urandom"},
		Run:     programs,
		Exec:    true,
		Offline: true,
	}
	// Where the environment points the loaders to.
	for _, name := range []string{"LD_LIBRARY_PATH", "VK_DRIVER_FILES", "VK_ICD_FILENAMES", "VK_ADD_DRIVER_FILES"} {
		for _, f := range strings.Split(os.Getenv(name), ":") {
			if filepath.IsAbs(f) && filepath.Clean(f) != "/" {
				p.Read = append(p.Read, f)
			}
		}
	}
	nv, _ := filepath.Glob("/dev/nvidia*")
	p.Devices = append(p.Devices, nv...)
	return p
}
