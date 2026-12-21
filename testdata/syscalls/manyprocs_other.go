//go:build !amd64

package main

func init() { checks["manyprocs"] = func() {} }

// On arm64 an address space takes one of 255 ASIDs (pt.TaggedTLB), so 300
// processes cannot run at once.
