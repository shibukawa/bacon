package vm

import "github.com/shibukawa/bacon/internal/winstub"

func usesWHP() bool { return !UseInterpreter() && !MayStartProcesses() }

// PrepareStubs does what a confined process of the program exe cannot do
// itself to run guest code in stubs.
func PrepareStubs(exe string) error {
	if !MayStartProcesses() {
		return nil
	}
	return winstub.PrepareImage(exe)
}
