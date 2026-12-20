package image

import "github.com/shibukawa/bacon/internal/home"

// DefaultRoot is the directory of the store's data (see package home).
func DefaultRoot() string { return home.Root() }

// CacheFor is where the store at root keeps the layers that were pulled.
func CacheFor(root string) string { return home.Cache(root) }
