//go:build !arm64

package mm

// Untag returns va: only arm64 has tagged addresses (tag_arm64.go).
func Untag(va uint64) uint64 { return va }
