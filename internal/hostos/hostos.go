// Package hostos holds the small operating system dependent operations of
// tct that do not deserve a package of their own: starting helper
// processes, file locks, private files, opening a URL, system CPU time.
// Each has an implementation in hostos_windows.go and hostos_unix.go.
package hostos

import "errors"

// ErrLocked means that another process holds a lock.
var ErrLocked = errors.New("in use by another tct process")
