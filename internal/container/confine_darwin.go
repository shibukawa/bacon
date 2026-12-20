package container

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/guestguard"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/lockdown"
	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/virgl"
	"github.com/shibukawa/bacon/internal/vm"
)

// Confine confines the process to what container id needs (package
// lockdown: a Seatbelt profile), before any of its guest code runs: the
// images, its own directories (OwnDirs) and write, its bind mounts, the
// stubs that run guest code without Hypervisor.framework and, for --gpus,
// virglrenderer. The process of a container (package shim) and that of a
// build step call it. BACON_LOCKDOWN=off leaves it unconfined; =require
// makes it fail rather than run unconfined.
func Confine(store *image.Store, id string, binds []Bind, write []string, _ Uses) error {
	if lockdown.Disabled() {
		return nil
	}
	p := Policy(store, id, binds)
	p.Write = append(p.Write, write...)
	// Now, while the process can: the shared page cache is reached
	// through the other processes that hold it, and the mark that lets
	// the guest's connections through the host is a file (guestguard).
	pcache.Default(store.Root, vm.CacheUnit())
	if err := guestguard.MarkProcess(); err != nil {
		return err
	}
	st, err := lockdown.Apply(p)
	if err == nil && !st.Sandbox {
		err = errors.New("no sandbox")
	}
	if err != nil {
		if lockdown.Required() {
			return fmt.Errorf("lockdown: %w", err)
		}
		fmt.Fprintf(os.Stderr, "bacon: container %.12s is not confined fully (%v)\n", id, err)
	}
	if os.Getenv("BACON_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "bacon: container %.12s confined: %v\n", id, st)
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
		Read: []string{filepath.Join(root, "layers"), filepath.Join(store.Cache, "layers"), filepath.Join(root, "images"), filepath.Join(root, "blobs")},
		// The translations of the stub backend are shared by the
		// containers, like the page cache.
		Write: append(OwnDirs(store, id), xlateCache(root)),
	}
	// This program (a link to bacon in the store, procname.Exe).
	if exe, err := os.Executable(); err == nil {
		p.Read = append(p.Read, filepath.Dir(exe))
	}
	for _, b := range binds {
		if b.ReadOnly {
			p.Read = append(p.Read, b.Host)
		} else {
			p.Write = append(p.Write, b.Host)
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
