package vfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// HostWatchSupported reports whether WatchHost works on this OS.
const HostWatchSupported = true

// inotify watches single directories, so a bind mount gets one watch per
// directory below it, added as directories appear.
const watchMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF |
	unix.IN_DONT_FOLLOW | unix.IN_ONLYDIR | unix.IN_EXCL_UNLINK

type inotifyWatch struct {
	s    *hostSync
	fd   int
	dirs map[int32]string // watch descriptor -> directory relative to the root ("" for it)
	full bool             // the user's limit of watches was reached
}

// WatchHost keeps the bind mount root (from NewHostDir) in step with changes
// by host programs and reports them to notify. If only is not empty, just
// this file in root is watched. Nothing is reported after stop returned.
func WatchHost(root *Inode, only string, notify HostNotify) (stop func(), err error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	quit, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	w := &inotifyWatch{s: &hostSync{root: root, only: only, notify: notify}, fd: fd, dirs: map[int32]string{}}
	if only != "" {
		err = w.add("")
	} else {
		err = w.addTree("")
	}
	if err != nil {
		unix.Close(fd)
		unix.Close(quit)
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.s.all() // a tree from a checkpoint may be out of date
		w.run(quit)
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			unix.Write(quit, []byte{1, 0, 0, 0, 0, 0, 0, 0})
			<-done
			unix.Close(fd)
			unix.Close(quit)
		})
	}, nil
}

// add watches the directory rel.
func (w *inotifyWatch) add(rel string) error {
	wd, err := unix.InotifyAddWatch(w.fd, filepath.Join(w.s.root.Host, rel), watchMask)
	if err != nil {
		return err
	}
	w.dirs[int32(wd)] = rel
	return nil
}

// addTree watches rel and the directories below it. Only the first one
// must succeed: the others may be gone already or not readable.
func (w *inotifyWatch) addTree(rel string) error {
	top := filepath.Join(w.s.root.Host, rel)
	return filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
		if path == top {
			if err != nil {
				return err
			}
			return w.add(rel)
		}
		if err != nil || !d.IsDir() || w.full {
			return nil
		}
		r, _ := filepath.Rel(w.s.root.Host, path)
		if err := w.add(r); errors.Is(err, unix.ENOSPC) {
			// The user's limit of watches (fs.inotify.max_user_watches):
			// changes below the directories left out go unnoticed.
			w.full = true
			return filepath.SkipAll
		}
		return nil
	})
}

// forget drops the watches of rel and the directories below it, which have
// moved away.
func (w *inotifyWatch) forget(rel string) {
	for wd, d := range w.dirs {
		if d == rel || strings.HasPrefix(d, rel+"/") {
			unix.InotifyRmWatch(w.fd, uint32(wd))
			delete(w.dirs, wd)
		}
	}
}

func (w *inotifyWatch) run(quit int) {
	buf := make([]byte, 64<<10)
	fds := []unix.PollFd{{Fd: int32(w.fd), Events: unix.POLLIN}, {Fd: int32(quit), Events: unix.POLLIN}}
	for {
		if _, err := unix.Poll(fds, -1); err != nil && err != unix.EINTR {
			return
		}
		if fds[1].Revents != 0 {
			return
		}
		n, err := unix.Read(w.fd, buf)
		if err == unix.EAGAIN || err == unix.EINTR {
			continue
		}
		if err != nil || n <= 0 {
			return
		}
		w.events(buf[:n])
	}
}

// events handles one read of events, each path once.
func (w *inotifyWatch) events(b []byte) {
	var paths []string
	seen := map[string]bool{}
	rescan := false
	for off := 0; off+unix.SizeofInotifyEvent <= len(b); {
		ev := (*unix.InotifyEvent)(unsafe.Pointer(&b[off]))
		name := ""
		if ev.Len > 0 {
			raw := b[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)]
			if i := strings.IndexByte(string(raw), 0); i >= 0 {
				raw = raw[:i]
			}
			name = string(raw)
		}
		off += unix.SizeofInotifyEvent + int(ev.Len)

		dir, known := w.dirs[ev.Wd]
		switch {
		case ev.Mask&unix.IN_Q_OVERFLOW != 0:
			rescan = true
			continue
		case ev.Mask&unix.IN_IGNORED != 0:
			delete(w.dirs, ev.Wd)
			continue
		case !known:
			continue
		case ev.Mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF) != 0:
			if dir == "" {
				rescan = true // the root itself
			}
			continue
		case name == "":
			continue
		}
		rel := filepath.Join(dir, name)
		if w.s.only != "" && rel != w.s.only {
			continue
		}
		if ev.Mask&unix.IN_ISDIR != 0 && w.s.only == "" {
			switch {
			case ev.Mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
				w.addTree(rel)
			case ev.Mask&unix.IN_MOVED_FROM != 0:
				w.forget(rel)
			}
		}
		if !seen[rel] {
			seen[rel] = true
			paths = append(paths, rel)
		}
	}
	if rescan {
		w.s.all()
		return
	}
	for _, p := range paths {
		w.s.path(p)
	}
}
