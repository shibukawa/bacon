//go:build !linux

package container

import "github.com/shibukawa/bacon/internal/image"

// Confine does nothing here: other systems confine the process otherwise.
func Confine(store *image.Store, id string, binds []Bind, write []string) error { return nil }
