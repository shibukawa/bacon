package vm

import (
	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/winstub"
)

func usesWHP() bool { return !UseInterpreter() && !MayStartProcesses() }

// CacheUnit returns the size of the pages of the shared page cache
// (pcache.Default) that NewMachine's backend can map.
func CacheUnit() int {
	if MayStartProcesses() {
		return pcache.BlockSize
	}
	return pcache.PageSize
}

// PrepareStubs does what a confined process of the program exe cannot do
// itself to run guest code in stubs.
func PrepareStubs(exe string) error {
	if !MayStartProcesses() {
		return nil
	}
	return winstub.PrepareImage(exe)
}
