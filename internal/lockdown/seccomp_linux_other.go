//go:build linux && !amd64 && !arm64

package lockdown

// applySeccomp has no filter for this architecture yet.
func applySeccomp(p Policy) error { return errNoSeccomp }
