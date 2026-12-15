// Package hostos holds the small operating system dependent operations of
// bacon that do not deserve a package of their own: starting helper
// processes, file locks, private files, opening a URL, system CPU time.
// Each has an implementation in hostos_windows.go and hostos_unix.go.
package hostos

import (
	"bytes"
	"errors"
	"io"
)

// ErrLocked means that another process holds a lock.
var ErrLocked = errors.New("in use by another bacon process")

// TailWriter forwards to W, if there is one, and keeps the end of what was
// written: the last words of a helper process tell why it ended.
type TailWriter struct {
	W   io.Writer
	buf []byte
}

func (t *TailWriter) Write(p []byte) (int, error) {
	if t.W != nil {
		t.W.Write(p)
	}
	t.buf = append(t.buf, p...)
	if n := len(t.buf) - 4096; n > 0 {
		t.buf = append([]byte(nil), t.buf[n:]...)
	}
	return len(p), nil
}

// String may be called after the process ended.
func (t *TailWriter) String() string { return string(bytes.TrimSpace(t.buf)) }
