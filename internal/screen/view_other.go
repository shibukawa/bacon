//go:build !(darwin && arm64) && !windows

package screen

// View reports that this system has no viewer yet.
func View(name, title string, o Options) error { return ErrUnsupported }
