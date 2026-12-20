package vm

import "github.com/shibukawa/bacon/internal/pcache"

func usesWHP() bool { return true }

// PrepareStubs has nothing to do: there are no stubs.
func PrepareStubs(exe string) error { return nil }

// CacheUnit returns the size of the pages of the shared page cache
// (pcache.Default) that NewMachine's backend can map.
func CacheUnit() int { return pcache.PageSize }
