//go:build !linux

package shim

import "github.com/shibukawa/bacon/internal/image"

// confine does nothing here: other systems confine the process otherwise.
func confine(r *startRequest, store *image.Store) error { return nil }
