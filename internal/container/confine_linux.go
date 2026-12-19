package container

import (
	"errors"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/lockdown"
	"github.com/shibukawa/bacon/internal/vm"
)

// statusError says why st is not confinement enough.
func statusError(st lockdown.Status) error {
	if st.Landlock == 0 {
		return errors.New("the kernel has no Landlock")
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
	// Without KVM, guest code runs in stub processes that it starts (from
	// memfds) and, with ptrace, traces.
	p.Exec = !vm.WillUseKVM()
	p.Ptrace = p.Exec
	return p
}
