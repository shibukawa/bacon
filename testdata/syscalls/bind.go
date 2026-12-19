package main

import (
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// bind prepares files in the bind mount /d for bind2, which runs in another
// container.
func init() {
	checks["bind"] = func() {
		must(os.Chdir("/d"))
		must(os.WriteFile("f", []byte("one"), 0o600))
		must(os.Chown("f", 1000, 1001))
		must(os.Chmod("f", os.ModeSetuid|0o751))
		old := time.Unix(1e9, 5000)
		must(os.Chtimes("f", old, old))
		must(os.Mkdir("dir", 0o700))
		must(os.Chown("dir", 7, 8))
		must(os.Symlink("dir/../f", "link"))
		must(unix.Mkfifo("fifo", 0o640))
		must(os.WriteFile("g", []byte("two"), 0o644))
		must(unix.Renameat2(unix.AT_FDCWD, "f", unix.AT_FDCWD, "g", unix.RENAME_EXCHANGE))
		fd, err := unix.Open("/d", unix.O_TMPFILE|unix.O_RDWR, 0o620)
		must(err)
		unix.Write(fd, []byte("late name"))
		must(unix.Linkat(unix.AT_FDCWD, fmt.Sprint("/proc/self/fd/", fd), unix.AT_FDCWD, "t", unix.AT_SYMLINK_FOLLOW))
		must(os.WriteFile(`..\escape`, nil, 0o644))
		// A change of the content takes the set-user-ID bit of others.
		h, err := os.OpenFile("suid", os.O_CREATE|os.O_WRONLY, 0o777)
		must(err)
		must(h.Chmod(os.ModeSetuid | 0o777))
		must(h.Chown(5, 5))
		h.Close()
		check(os.Rename("f", "/f") != nil, "rename to another file system")
	}
	checks["bind2"] = func() {
		must(os.Chdir("/d"))
		for _, w := range []struct {
			name     string
			mode     uint32
			uid, gid uint32
		}{
			{"g", unix.S_IFREG | 0o4751, 1000, 1001}, {"f", unix.S_IFREG | 0o644, 0, 0}, {"dir", unix.S_IFDIR | 0o700, 7, 8},
			{"link", unix.S_IFLNK | 0o777, 0, 0}, {"fifo", unix.S_IFIFO | 0o640, 0, 0}, {"t", unix.S_IFREG | 0o600, 0, 0},
			{"suid", unix.S_IFREG | 0o777, 5, 5}, {`..\escape`, unix.S_IFREG | 0o644, 0, 0},
		} {
			var st unix.Stat_t
			err := unix.Lstat(w.name, &st)
			if w.name == "fifo" && os.Getenv("HOST_OS") != "windows" {
				// Linux has no attributes of users on named pipes, macOS
				// has no named pipes in bind mounts that stay.
				check(os.Getenv("HOST_OS") != "linux" || err == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO, "fifo: mode %o, %v", st.Mode, err)
				continue
			}
			check(err == nil && st.Mode == w.mode && st.Uid == w.uid && st.Gid == w.gid,
				"%s: mode %o, owner %d:%d, %v", w.name, st.Mode, st.Uid, st.Gid, err)
		}
		fi, err := os.Stat("g")
		check(err == nil && fi.ModTime().Equal(time.Unix(1e9, 5000)), "the time of g: %v %v", fi.ModTime(), err)
		b, err := os.ReadFile("link")
		check(string(b) == "two", "through the link: %q %v", b, err)
		b, err = os.ReadFile("t")
		check(string(b) == "late name", "the file that had no name: %q %v", b, err)
		var st syscall.Stat_t
		syscall.Stat(".", &st)
		check(st.Nlink == 3, "%d links to the directory", st.Nlink)
	}
}
