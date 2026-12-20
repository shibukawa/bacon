package vfs

import (
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// HostWatchSupported reports whether WatchHost works on this OS.
const HostWatchSupported = true

// WatchHost keeps the bind mount root (from NewHostDir) in step with changes
// by Windows programs and reports them to notify. If only is not empty, just
// this file in root is watched. Nothing is reported after stop returned.
func WatchHost(root *Inode, only string, notify HostNotify) (stop func(), err error) {
	dir, err := openWatched(root.Host)
	if err != nil {
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	changed, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		windows.CloseHandle(dir)
		return nil, err
	}
	quit, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(dir)
		windows.CloseHandle(changed)
		return nil, err
	}
	s := newHostSync(root, only, notify)
	started, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread() // pending I/O belongs to the thread
		defer runtime.UnlockOSThread()
		s.watch(dir, changed, quit, started)
		windows.CloseHandle(dir)
		windows.CloseHandle(changed)
	}()
	stop = func() {
		windows.SetEvent(quit)
		<-done
		windows.CloseHandle(quit)
	}
	if err := <-started; err != nil {
		stop()
		return nil, &os.PathError{Op: "watch", Path: root.Host, Err: err}
	}
	return stop, nil
}

// openWatched opens a directory for overlapped requests.
func openWatched(path string) (windows.Handle, error) {
	if brokered(path) {
		return askOpen(path, windows.FILE_LIST_DIRECTORY, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
}

// changedEA notifies of extended attributes, where the modes and owners are
// that containers set (FILE_NOTIFY_CHANGE_EA of NtNotifyChangeDirectoryFile).
// A symbolic link of a container is an empty file until it gets its
// attribute.
const changedEA = 0x80

func (s *hostSync) watch(dir, changed, quit windows.Handle, started chan<- error) {
	const size = 64 << 10 // the most that network shares support
	buf := make([]uint32, size/4)
	base := (*byte)(unsafe.Pointer(&buf[0]))
	ov := &windows.Overlapped{HEvent: changed}
	// WaitForMultipleObjects hands its address on as a uintptr: on the
	// stack, which moves as it grows, it would not be safe.
	events := []windows.Handle{quit, changed}
	// Windows writes to buf and ov while a request is pending.
	var pin runtime.Pinner
	pin.Pin(base)
	pin.Pin(ov)
	pin.Pin(&events[0])
	defer pin.Unpin()
	request := func() error {
		return windows.ReadDirectoryChanges(dir, base, size, s.only == "",
			windows.FILE_NOTIFY_CHANGE_FILE_NAME|windows.FILE_NOTIFY_CHANGE_DIR_NAME|
				windows.FILE_NOTIFY_CHANGE_SIZE|windows.FILE_NOTIFY_CHANGE_LAST_WRITE|
				changedEA|windows.FILE_NOTIFY_CHANGE_ATTRIBUTES, nil, ov, 0)
	}
	err := request()
	started <- err
	if err == nil {
		s.all() // a tree from a checkpoint may be out of date
	}
	for err == nil {
		if i, e := windows.WaitForMultipleObjects(events, false, windows.INFINITE); e != nil || i == windows.WAIT_OBJECT_0 {
			var n uint32
			windows.CancelIoEx(dir, ov)
			windows.GetOverlappedResult(dir, ov, &n, true)
			return
		}
		var n uint32
		if e := windows.GetOverlappedResult(dir, ov, &n, false); e != nil && e != windows.ERROR_NOTIFY_ENUM_DIR {
			return // the directory is gone
		}
		names := changedNames(base, n)
		err = request() // changes meanwhile are queued
		if n == 0 {
			s.all() // too many changes to list
			continue
		}
		for _, name := range names {
			if s.only == "" || name == s.only {
				s.path(name)
			}
		}
	}
}

// changedNames lists the paths in the n bytes of FILE_NOTIFY_INFORMATION at
// p, each once.
func changedNames(p *byte, n uint32) []string {
	var names []string
	seen := map[string]bool{}
	for off := uint32(0); off < n; {
		fi := (*windows.FileNotifyInformation)(unsafe.Add(unsafe.Pointer(p), off))
		name := windows.UTF16ToString(unsafe.Slice(&fi.FileName, fi.FileNameLength/2))
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		if fi.NextEntryOffset == 0 {
			break
		}
		off += fi.NextEntryOffset
	}
	return names
}

// isHostName reports whether the existing file path is called name, not just
// the same in another case.
func isHostName(path, name string) bool {
	if brokered(path) {
		h, err := openMeta(path, windows.FILE_READ_ATTRIBUTES)
		if err != nil {
			return !os.IsNotExist(err)
		}
		defer windows.CloseHandle(h)
		b := make([]uint16, windows.MAX_LONG_PATH)
		n, err := windows.GetFinalPathNameByHandle(h, &b[0], uint32(len(b)), 0)
		return err != nil || int(n) > len(b) || filepath.Base(windows.UTF16ToString(b[:n])) == name
	}
	p, err := windows.UTF16PtrFromString(filepath.Clean(path))
	if err != nil {
		return false
	}
	var d windows.Win32finddata
	h, err := windows.FindFirstFile(p, &d)
	if err != nil {
		return !os.IsNotExist(err)
	}
	windows.FindClose(h)
	return windows.UTF16ToString(d.FileName[:]) == name
}
