package image

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/shibukawa/bacon/internal/layerfile"
)

// WriteFile replaces a file atomically: a crash leaves either the old or the
// new content, and concurrent writers and readers are fine.
func WriteFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "tmp-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = syncFile(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = replace(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// replace renames tmp to path. Windows refuses that while someone has path
// open, which lasts only moments for the small files of a store.
func replace(tmp, path string) error {
	const (
		accessDenied     = syscall.Errno(5)
		sharingViolation = syscall.Errno(32)
	)
	deadline := time.Now().Add(5 * time.Second)
	for wait := time.Millisecond; ; wait = min(2*wait, 100*time.Millisecond) {
		err := os.Rename(tmp, path)
		if err == nil || !errors.Is(err, accessDenied) && !errors.Is(err, sharingViolation) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
	}
}

// replaceLayer moves a verified layer to its place. A layer that is there
// already has the same contents and may be open for long.
func replaceLayer(tmp, path string) error {
	same := func() bool {
		a, err := layerfile.Size(tmp)
		if err != nil {
			return false
		}
		b, err := layerfile.Size(path)
		return err == nil && a == b
	}
	if err := os.Rename(tmp, path); err != nil {
		if !same() {
			return replace(tmp, path)
		}
		os.Remove(tmp)
	}
	return nil
}
