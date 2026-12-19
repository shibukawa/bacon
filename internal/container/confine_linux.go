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
	"github.com/shibukawa/bacon/internal/vm"
)

// Confine confines the process to what container id needs (package
// lockdown), before any of its guest code runs: the images, its own
// directories (OwnDirs) and write, its bind mounts. The process of a
// container (package shim) and that of a build step call it.
// BACON_LOCKDOWN=off leaves it unconfined; =require makes it fail rather
// than run unconfined.
func Confine(store *image.Store, id string, binds []Bind, write []string) error {
	if lockdown.Disabled() {
		return nil
	}
	p := Policy(store, id, binds)
	p.Write = append(p.Write, write...)
	// Now, while the process can: the shared page cache is reached
	// through the other processes that hold it, and the mark that lets
	// the guest's connections through the host is a file (guestguard).
	pcache.Default(store.Root)
	if err := guestguard.MarkProcess(); err != nil {
		return err
	}
	st, err := lockdown.Apply(p)
	if err == nil && st.Landlock == 0 {
		err = errors.New("the kernel has no Landlock")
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

// Policy is what the process of container id may still reach.
func Policy(store *image.Store, id string, binds []Bind) lockdown.Policy {
	root := store.Root
	p := lockdown.Policy{
		// The images, and what the kernel reads of the host: names and
		// time zones (with where /etc links to), CPUs and cgroups.
		Read: []string{
			filepath.Join(root, "layers"), filepath.Join(root, "images"), filepath.Join(root, "blobs"),
			"/etc", "/usr/share/zoneinfo", "/usr/share/ca-certificates", "/run/systemd/resolve",
			"/proc", "/sys",
		},
		Write:   OwnDirs(store, id),
		Devices: []string{"/dev/kvm", "/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom"},
	}
	for _, b := range binds {
		if b.ReadOnly {
			p.Read = append(p.Read, b.Host)
		} else {
			p.Write = append(p.Write, b.Host)
		}
	}
	// Without KVM, guest code runs in stub processes that it starts (from
	// memfds) and, with ptrace, traces.
	p.Exec = !vm.WillUseKVM()
	p.Ptrace = p.Exec
	return p
}
