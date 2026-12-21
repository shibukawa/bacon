// Command mkdirrace makes threads create one name together in the directory
// given, the ways programs use to take something for themselves: open with
// O_EXCL, mkdir with EEXIST ignored and a file each in the directory (as
// PostgreSQL's shared file sets do), link, rename with RENAME_NOREPLACE. Of
// each, one thread must win and the others' files must stay. It also makes a
// file in a directory that it works in after removing it, which fails with
// ENOENT. It prints what went wrong, or "ok".
package main

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const threads, rounds = 8, 200

var failed bool

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	failed = true
}

// together runs f in threads that start at once and counts how many
// succeeded; other errors than EEXIST are reported.
func together(f func(i int) error) int {
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	start := make(chan struct{})
	for i := range threads {
		wg.Go(func() {
			<-start
			err := f(i)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case !errors.Is(err, os.ErrExist):
				fail("thread %d: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	return won
}

func main() {
	dir := os.Args[1]
	for r := range rounds {
		d := fmt.Sprintf("%s/r%d", dir, r)
		if won := together(func(i int) error {
			if err := os.Mkdir(d, 0o700); err != nil && !os.IsExist(err) {
				return err
			}
			f, err := os.OpenFile(fmt.Sprintf("%s/%d", d, i), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err == nil {
				f.Close()
			}
			return err
		}); won != threads {
			fail("round %d: %d of %d files made in the directory", r, won, threads)
		}
		if names, _ := os.ReadDir(d); len(names) != threads {
			fail("round %d: %d of %d files in the directory", r, len(names), threads)
		}
		if won := together(func(int) error {
			f, err := os.OpenFile(d+"/lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err == nil {
				f.Close()
			}
			return err
		}); won != 1 {
			fail("round %d: O_EXCL: %d threads won", r, won)
		}
		if won := together(func(i int) error {
			return os.Link(fmt.Sprintf("%s/%d", d, i), d+"/link")
		}); won != 1 {
			fail("round %d: link: %d threads won", r, won)
		}
		if won := together(func(i int) error {
			return unix.Renameat2(unix.AT_FDCWD, fmt.Sprintf("%s/%d", d, i), unix.AT_FDCWD, d+"/renamed", unix.RENAME_NOREPLACE)
		}); won != 1 {
			fail("round %d: RENAME_NOREPLACE: %d threads won", r, won)
		}
	}
	gone := dir + "/gone"
	if err := os.Mkdir(gone, 0o700); err != nil {
		fail("mkdir: %v", err)
	}
	if err := os.Chdir(gone); err != nil {
		fail("chdir: %v", err)
	}
	if err := os.Remove(gone); err != nil {
		fail("rmdir: %v", err)
	}
	if _, err := os.Create("f"); !errors.Is(err, syscall.ENOENT) {
		fail("a file made in a removed directory: %v, want ENOENT", err)
	}
	if !failed {
		fmt.Println("ok")
	}
}
