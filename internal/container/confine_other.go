//go:build !linux && !darwin

package container

import (
	"fmt"
	"runtime"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/lockdown"
)

// Confine cannot confine the process here (package lockdown has nothing for
// this system yet): it runs unconfined, unless BACON_LOCKDOWN=require asks
// to fail instead.
func Confine(store *image.Store, id string, binds []Bind, write []string) error {
	if lockdown.Required() {
		return fmt.Errorf("BACON_LOCKDOWN=require: bacon cannot confine containers on %s yet (leave BACON_LOCKDOWN unset to run them unconfined)", runtime.GOOS)
	}
	return nil
}
