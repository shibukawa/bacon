package vm

import "github.com/shibukawa/bacon/internal/pcache"

// Only Windows needs a token to make a VM (confined_windows.go).

func UsesHypervisor() bool      { return false }
func UseToken(uint64)           {}
func DropToken()                {}
func PrepareStubs(string) error { return nil }

// CacheUnit returns the size of the pages of the shared page cache
// (pcache.Default) that NewMachine's backend can map: the stub maps memory in
// blocks of the host's 16 KB pages, so its cache has pages that size.
func CacheUnit() int {
	if usesStub() {
		return pcache.BlockSize
	}
	return pcache.PageSize
}
