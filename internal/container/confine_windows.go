package container

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/guestguard"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/lockdown"
	"github.com/shibukawa/bacon/internal/virgl"
	"github.com/shibukawa/bacon/internal/vm"
)

// process is what the process of container id may write: its own directory
// and write.
func process(root, id string, write []string) lockdown.Process {
	p := lockdown.Process{Root: root, Write: append([]string{filepath.Join(root, "containers", id)}, write...)}
	if lib, err := virgl.Locate(); err == nil {
		p.Programs = []string{lib}
	}
	return p
}

// Prepare makes cmd, the process of container id (package shim) or that of a
// build step, start confined: on Windows a process that runs cannot limit the
// files that it reaches any more. Confine in the process does the rest. done
// must be called after cmd has started or failed to. If it cannot be confined
// it starts as it is, except with BACON_LOCKDOWN=require.
func Prepare(cmd *exec.Cmd, root, id string, write []string) (done func(), err error) {
	if lockdown.Disabled() {
		return func() {}, nil
	}
	done, err = lockdown.Prepare(cmd, process(root, id, write))
	if err == nil {
		err = vm.PrepareStubs(cmd.Path)
	}
	if err != nil && lockdown.Required() {
		done()
		return func() {}, fmt.Errorf("lockdown: %w", err)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "bacon: container %.12s is not confined fully (%v)\n", id, err)
	}
	return done, nil
}

// Started must be called right after the start of a process of Prepare, with
// its ID, before it gets anything to do, and release after its end.
func Started(pid int) (release func(), err error) {
	if lockdown.Disabled() {
		return func() {}, nil // it does this itself
	}
	return guestguard.MarkChild(pid)
}

// HypervisorToken gives the process pid, which started after Prepare with the
// same arguments, what it needs to make a VM, for UseToken. It returns 0 if
// it needs nothing.
func HypervisorToken(pid int, root, id string, write []string) (uint64, error) {
	if lockdown.Disabled() || !vm.UsesHypervisor() {
		return 0, nil
	}
	return lockdown.HypervisorToken(pid, process(root, id, write))
}

// Confine takes from the process what it does not need (package lockdown),
// before any of its guest code runs. The process of a container (package
// shim) and that of a build step call it. The files that it reaches are
// limited since it started (Prepare). BACON_LOCKDOWN=off leaves the process
// as it is; =require makes it fail rather than run unconfined.
func Confine(store *image.Store, id string, binds []Bind, write []string, _ Uses) error {
	if lockdown.Disabled() {
		return nil
	}
	st, err := lockdown.Apply(lockdown.Policy{Exec: vm.MayStartProcesses()})
	if !st.Files {
		err = errors.Join(errors.New("it reaches all files of the user"), err)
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
