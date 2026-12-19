//go:build !linux && !darwin

package container

import (
	"fmt"
	"os"
	"runtime"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/lockdown"
	"github.com/shibukawa/bacon/internal/vm"
)

// Confine takes from the process what it does not need (package lockdown),
// before any of its guest code runs. The process of a container (package
// shim) and that of a build step call it. BACON_LOCKDOWN=off leaves the
// process as it is; =require makes it fail, since the files that it reaches
// cannot be limited here.
func Confine(store *image.Store, id string, binds []Bind, write []string, _ Uses) error {
	if lockdown.Disabled() {
		return nil
	}
	if lockdown.Required() {
		return fmt.Errorf("lockdown: BACON_LOCKDOWN=require: bacon cannot limit the files that a container's process reaches on %s (only on Linux)", runtime.GOOS)
	}
	st, err := lockdown.Apply(lockdown.Policy{Exec: vm.MayStartProcesses()})
	if err != nil {
		fmt.Fprintf(os.Stderr, "bacon: container %.12s is not confined fully (%v)\n", id, err)
	}
	if os.Getenv("BACON_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "bacon: container %.12s confined: %v\n", id, st)
	}
	return nil
}
