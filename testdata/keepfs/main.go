// Command keepfs changes files in every way a container can and lists them,
// to check that they outlive a restart (see internal/shim).
//
//	keepfs change     change files of the image, create others, then list
//	keepfs list       print /img and /new with all metadata
//	keepfs wait FILE  create FILE, then wait forever
//	keepfs tick       print a counter every 5 ms, forever
//	keepfs cat FILE   print FILE
//	keepfs spawn N    start N processes that sleep, until one fails
package main

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func check(err error) {
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
}

func main() {
	syscall.Umask(0)
	switch os.Args[1] {
	case "change":
		change()
		list()
	case "list":
		list()
	case "wait":
		check(os.WriteFile(os.Args[2], []byte("late"), 0o644))
		fmt.Println("ready")
		for {
			time.Sleep(time.Hour)
		}
	case "tick":
		for i := 0; ; i++ {
			fmt.Println(i)
			time.Sleep(5 * time.Millisecond)
		}
	case "cat":
		b, err := os.ReadFile(os.Args[2])
		check(err)
		os.Stdout.Write(b)
	case "spawn":
		var n int
		fmt.Sscan(os.Args[2], &n)
		for i := 0; i < n; i++ {
			if _, err := syscall.ForkExec("/keepfs", []string{"/keepfs", "sleep"}, nil); err != nil {
				fmt.Printf("started %d: %v\n", i, err)
				return
			}
		}
		fmt.Printf("started %d\n", n)
	case "sleep":
		time.Sleep(time.Hour)
	}
}

func change() {
	// Files of the image.
	f, err := os.OpenFile("/img/edit", os.O_WRONLY|os.O_APPEND, 0)
	check(err)
	_, err = f.WriteString("+more")
	check(err)
	check(f.Close())
	check(os.Remove("/img/delete"))
	check(os.RemoveAll("/img/deldir"))
	check(os.Rename("/img/rename", "/img/renamed"))
	check(os.Rename("/img/dir", "/img/moved"))
	check(os.Link("/img/link", "/img/linked"))
	check(syscall.Chmod("/img/meta", 0o4750))
	check(os.Chown("/img/meta", 12, 34))
	check(syscall.Chmod("/img/meta", 0o4750)) // chown drops set-user-ID
	check(syscall.Setxattr("/img/meta", "user.note", []byte("a\x00b"), 0))

	// New files.
	check(os.MkdirAll("/new/sub", 0o755))
	check(os.Chown("/new/sub", 5, 6))
	check(syscall.Chmod("/new/sub", 0o2710))
	check(syscall.Setxattr("/new/sub", "user.dir", []byte("d"), 0))
	check(os.WriteFile("/new/file", []byte("one"), 0o640))
	check(os.Link("/new/file", "/new/sub/hard"))
	check(os.Symlink("../file", "/new/sub/soft"))
	check(syscall.Mkfifo("/new/fifo", 0o600))
	check(os.WriteFile("/new/Case", []byte("upper"), 0o644)) // one file on Windows
	check(os.WriteFile("/new/case", []byte("lower"), 0o644))
	check(os.WriteFile("/new/gone", []byte("gone"), 0o644))
	check(os.Remove("/new/gone"))
	check(os.WriteFile("/new/tmp", []byte("replaces"), 0o644))
	check(os.WriteFile("/new/target", []byte("replaced"), 0o600))
	check(os.Rename("/new/tmp", "/new/target"))
	check(os.Chtimes("/new/file", time.Unix(1, 0), time.Unix(1234567890, 123456789)))
}

// list prints one line for each file. The modification time is last.
func list() {
	for _, root := range []string{"/img", "/new"} {
		err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			check(err)
			var st syscall.Stat_t
			check(syscall.Lstat(p, &st))
			what := ""
			switch st.Mode & syscall.S_IFMT {
			case syscall.S_IFREG:
				b, err := os.ReadFile(p)
				check(err)
				if what = string(b); len(b) > 20 {
					what = fmt.Sprintf("%x", sha256.Sum256(b))
				}
			case syscall.S_IFLNK:
				what, err = os.Readlink(p)
				check(err)
			}
			fmt.Printf("%s %o %d:%d links=%d %q%s mtime=%d\n", p, st.Mode, st.Uid, st.Gid, st.Nlink, what, xattrs(p, &st), st.Mtim.Nano())
			return nil
		})
		check(err)
	}
}

func xattrs(p string, st *syscall.Stat_t) string {
	if st.Mode&syscall.S_IFMT == syscall.S_IFLNK {
		return ""
	}
	buf := make([]byte, 4096)
	n, err := syscall.Listxattr(p, buf)
	check(err)
	s := ""
	for _, k := range strings.Split(strings.TrimRight(string(buf[:n]), "\x00"), "\x00") {
		if k == "" {
			continue
		}
		v := make([]byte, 4096)
		n, err := syscall.Getxattr(p, k, v)
		check(err)
		s += fmt.Sprintf(" %s=%q", k, v[:n])
	}
	return s
}
