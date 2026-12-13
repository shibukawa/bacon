package vfs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// cloneWorkers is how many files cloneDir copies at once. Most files of a
// writable layer are small, so the time goes into creating and opening
// them; a few workers hide that (measured on ext4 for 985 files, 64 MB:
// 38 ms one by one, 15 ms with 4, no faster with more).
const cloneWorkers = 4

// cloneDir makes the empty directory dst a copy of the directory src, which
// holds only regular files (a writable layer). Linux has no directory
// clone: the files are copied a few at a time with copy_file_range (through
// io.Copy), which shares the blocks on file systems that can (btrfs, XFS
// with reflink, bcachefs) and copies inside the kernel on the others. It
// fails with errors.ErrUnsupported, having copied nothing, if src holds
// anything else.
func cloneDir(src, dst string) error {
	ents, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if !e.Type().IsRegular() {
			return errors.ErrUnsupported
		}
	}
	names := make(chan string)
	errs := make(chan error, 1)
	var wg sync.WaitGroup
	for range min(cloneWorkers, len(ents)) {
		wg.Go(func() {
			for name := range names {
				if err := copyFile(filepath.Join(src, name), filepath.Join(dst, name)); err != nil {
					select {
					case errs <- err:
					default:
					}
				}
			}
		})
	}
	for _, e := range ents {
		names <- e.Name()
	}
	close(names)
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
		return nil
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := openHost(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
