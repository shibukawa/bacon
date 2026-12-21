package vfs

import (
	"fmt"
	"os"
	"sync"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// The trees of directories in memory: of the writable layer (with files
// on the host) and of a tmpfs (all in memory).
func memoryTrees(t *testing.T) map[string]*Inode {
	return map[string]*Inode{
		"writable layer": NewDir(NewFS(t.TempDir()), 0o755),
		"tmpfs":          NewDir(NewFS(""), 0o1777),
	}
}

// Of the threads that create one name together, one succeeds and the
// others get EEXIST (O_EXCL, mkdir): the name is looked up and added with
// the directory locked.
func TestCreateExclusive(t *testing.T) {
	for name, root := range memoryTrees(t) {
		t.Run(name, func(t *testing.T) {
			for _, mode := range []uint32{S_IFREG | 0o600, S_IFDIR | 0o700} {
				for r := range 100 {
					made, n := 0, fmt.Sprintf("%o-%d", mode, r)
					var mu sync.Mutex
					var wg sync.WaitGroup
					for range 8 {
						wg.Go(func() {
							_, err := root.Create(n, mode, 0, 0)
							mu.Lock()
							defer mu.Unlock()
							switch err {
							case nil:
								made++
							case EEXIST:
							default:
								t.Error(err)
							}
						})
					}
					wg.Wait()
					if made != 1 {
						t.Fatalf("mode %o: %d threads made %q", mode, made, n)
					}
				}
			}
			if d := root.FS.Upper; d != "" {
				// One file of the host for each file: none of the losers'.
				ents, _ := os.ReadDir(d)
				if len(ents) != 100 {
					t.Errorf("%d files on the host, want 100", len(ents))
				}
			}
		})
	}
}

// Threads that mkdir one directory (EEXIST ignored) and make a file each in
// it, as PostgreSQL's shared file sets do, find all the files there: a
// directory is not replaced by another one of the same name.
func TestMkdirKeepsFiles(t *testing.T) {
	for name, root := range memoryTrees(t) {
		t.Run(name, func(t *testing.T) {
			for r := range 100 {
				n := fmt.Sprintf("d%d", r)
				var wg sync.WaitGroup
				for i := range 8 {
					wg.Go(func() {
						if _, err := root.Create(n, S_IFDIR|0o700, 0, 0); err != nil && err != EEXIST {
							t.Error(err)
						}
						if _, err := root.Child(n).Create(fmt.Sprint(i), S_IFREG|0o600, 0, 0); err != nil {
							t.Error(err)
						}
					})
				}
				wg.Wait()
				if got := len(root.Child(n).Names()); got != 8 {
					t.Fatalf("%d files in %s, want 8", got, n)
				}
			}
		})
	}
}

// rmdir and a file made in the directory meanwhile: either the directory
// is gone and the file was not made (ENOENT), or the directory stays with
// the file (ENOTEMPTY). Nothing is made in a removed directory.
func TestRmdirAndCreate(t *testing.T) {
	for name, root := range memoryTrees(t) {
		t.Run(name, func(t *testing.T) {
			for r := range 200 {
				n := fmt.Sprintf("d%d", r)
				d, err := root.Create(n, S_IFDIR|0o700, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				var rmErr, mkErr error
				var wg sync.WaitGroup
				wg.Go(func() { rmErr = root.Rmdir(n) })
				wg.Go(func() { _, mkErr = d.Create("f", S_IFREG|0o600, 0, 0) })
				wg.Wait()
				switch {
				case rmErr == nil && mkErr == ENOENT:
				case rmErr == ENOTEMPTY && mkErr == nil:
					if root.Child(n) != d || d.Child("f") == nil {
						t.Fatalf("round %d: the directory or its file is not there", r)
					}
				default:
					t.Fatalf("round %d: rmdir %v, create %v", r, rmErr, mkErr)
				}
			}
		})
	}
}

// Of the threads that link or rename (RENAME_NOREPLACE) to one name
// together, one succeeds.
func TestLinkAndRenameExclusive(t *testing.T) {
	for name, root := range memoryTrees(t) {
		t.Run(name, func(t *testing.T) {
			for r := range 100 {
				var srcs []*Inode
				for i := range 8 {
					c, err := root.Create(fmt.Sprintf("s%d-%d", r, i), S_IFREG|0o600, 0, 0)
					if err != nil {
						t.Fatal(err)
					}
					srcs = append(srcs, c)
				}
				for _, op := range []string{"link", "rename"} {
					made, n := 0, fmt.Sprintf("%s%d", op, r)
					var mu sync.Mutex
					var wg sync.WaitGroup
					for i, c := range srcs {
						wg.Go(func() {
							var err error
							if op == "link" {
								err = root.HardLink(n, c)
							} else {
								err = RenameNoReplace(root, fmt.Sprintf("s%d-%d", r, i), root, n)
							}
							mu.Lock()
							defer mu.Unlock()
							switch err {
							case nil:
								made++
							case EEXIST:
							default:
								t.Error(err)
							}
						})
					}
					wg.Wait()
					if made != 1 {
						t.Fatalf("%s: %d threads made %q", op, made, n)
					}
				}
			}
		})
	}
}
