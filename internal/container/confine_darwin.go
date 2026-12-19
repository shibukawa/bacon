package container

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/lockdown"
	"github.com/shibukawa/bacon/internal/virgl"
)

// statusError says why st is not confinement enough.
func statusError(st lockdown.Status) error {
	if !st.Sandbox {
		return errors.New("no sandbox")
	}
	return nil
}

// Policy is what the process of container id may still reach. The system's
// own files (libraries, frameworks, /etc) are package lockdown's.
func Policy(store *image.Store, id string, binds []Bind) lockdown.Policy {
	root := store.Root
	// Made now: once confined, the process cannot make it (nor its
	// parent, cache), and the path must be there to be resolved.
	os.MkdirAll(xlateCache(root), 0o755)
	p := lockdown.Policy{
		Read: []string{filepath.Join(root, "layers"), filepath.Join(root, "images"), filepath.Join(root, "blobs")},
		// The translations of the stub backend are shared by the
		// containers, like the page cache.
		Write: append(OwnDirs(store, id), xlateCache(root)),
	}
	// This program (a link to bacon in the store, procname.Exe).
	if exe, err := os.Executable(); err == nil {
		p.Read = append(p.Read, filepath.Dir(exe))
	}
	for _, b := range binds {
		dirs := []string{b.Host}
		if b.Meta != "" { // replaced by a new file next to it
			dirs = append(dirs, filepath.Dir(b.Meta))
		}
		if b.ReadOnly {
			p.Read = append(p.Read, dirs...)
		} else {
			p.Write = append(p.Write, dirs...)
		}
	}
	// Without Hypervisor.framework, guest code runs in bacon-stub
	// processes that it starts (internal/vm/stub_darwin_arm64.go).
	if stub := os.Getenv("BACON_STUB"); stub != "" {
		p.Stubs = append(p.Stubs, stub)
	}
	// --gpus all: virglrenderer, the render server that it starts and the
	// Vulkan libraries it loads, all from where the library is (bacon's
	// lib/ and libexec/, or Homebrew's prefix).
	if lib, err := virgl.Locate(); err == nil {
		prefix := filepath.Dir(filepath.Dir(lib))
		p.Read = append(p.Read, prefix)
		server := os.Getenv("RENDER_SERVER_EXEC_PATH")
		if server == "" {
			server = filepath.Join(prefix, "libexec", "virgl_render_server")
		}
		p.Programs = append(p.Programs, server)
		// Metal's cache of compiled shaders, which the user's programs
		// share: without it, each start of the render server compiles
		// them again (half a second).
		if c := lockdown.UserCacheDir(); c != "" {
			p.Write = append(p.Write, filepath.Join(c, "com.apple.metal"))
		}
	}
	return p
}
