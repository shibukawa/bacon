//go:build !(darwin && arm64) && !windows && !(linux && (amd64 || arm64))

package screen

// View reports that this system has no viewer yet.
func View(name, title string, o Options) error { return ErrUnsupported }
