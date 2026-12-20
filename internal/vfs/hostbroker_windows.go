package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A confined process of a container (package lockdown) cannot open the files
// of its bind mounts: they are the user's. It asks the server, which opens
// what is in the bind mounts and nothing else (HostServer), and works with
// the handle that it gets. What needs no more than a handle (reading, the
// mode and owner, deleting, the times) happens in the process itself.

// HostRequest asks for a file of a bind mount.
type HostRequest struct {
	Op   string // "open", "rename", "link" or "readlink"
	Path string
	To   string `json:",omitempty"` // of rename and link

	// Of open: the parameters of NtCreateFile.
	Access, Attributes, Disposition, Options uint32 `json:",omitempty"`
}

// HostReply is the answer to a HostRequest.
type HostReply struct {
	Handle uint64 `json:",omitempty"` // in the process that asked
	Text   string `json:",omitempty"` // of readlink
	Err    uint32 `json:",omitempty"` // a Windows error
}

// hostBroker asks the server; nil where the process opens files itself.
// hostRoots are the directories and files that it answers for.
var (
	hostBroker func(HostRequest) (HostReply, error)
	hostRoots  atomic.Pointer[[]string]
)

// SetHostBroker makes ask open the files of bind mounts, as soon as
// SetHostRoots says which those are. It must come before any use of them.
func SetHostBroker(ask func(HostRequest) (HostReply, error)) { hostBroker = ask }

// SetHostRoots sets the bind mounts (directories and files) whose files the
// function of SetHostBroker opens.
func SetHostRoots(roots []string) {
	l := make([]string, len(roots))
	for i, r := range roots {
		l[i] = filepath.Clean(r)
	}
	hostRoots.Store(&l)
}

// brokered reports whether the server opens path.
func brokered(path string) bool {
	if hostBroker == nil {
		return false
	}
	roots := hostRoots.Load()
	if roots == nil {
		return false
	}
	path = filepath.Clean(path)
	for _, r := range *roots {
		if _, ok := below(r, path); ok || strings.EqualFold(filepath.Dir(r), path) {
			return true
		}
	}
	return false
}

// below returns path relative to root ("" for root itself), if it is there.
// Both are clean.
func below(root, path string) (string, bool) {
	if len(path) < len(root) || !strings.EqualFold(path[:len(root)], root) {
		return "", false
	}
	rest := path[len(root):]
	switch {
	case rest == "":
		return "", true
	case os.IsPathSeparator(rest[0]):
		return rest[1:], true
	case os.IsPathSeparator(root[len(root)-1]): // C:\
		return rest, true
	}
	return "", false
}

func ask(r HostRequest) (HostReply, error) {
	a, err := hostBroker(r)
	if err != nil {
		return a, &os.PathError{Op: r.Op, Path: r.Path, Err: err}
	}
	if a.Err != 0 {
		return a, &os.PathError{Op: r.Op, Path: r.Path, Err: syscall.Errno(a.Err)}
	}
	return a, nil
}

// askOpen opens path through the server.
func askOpen(path string, access, disposition, options uint32) (windows.Handle, error) {
	a, err := ask(HostRequest{Op: "open", Path: path, Access: access | windows.SYNCHRONIZE | windows.FILE_READ_ATTRIBUTES,
		Attributes: windows.FILE_ATTRIBUTE_NORMAL, Disposition: disposition, Options: options})
	return windows.Handle(a.Handle), err
}

// askOpenFile is openHost through the server.
func askOpenFile(path string, flag int) (*os.File, error) {
	access := uint32(windows.GENERIC_READ)
	if flag&os.O_RDWR != 0 {
		access |= windows.GENERIC_WRITE
	}
	disposition := uint32(windows.FILE_OPEN)
	switch {
	case flag&os.O_EXCL != 0:
		disposition = windows.FILE_CREATE
	case flag&os.O_CREATE != 0:
		disposition = windows.FILE_OVERWRITE_IF
	}
	h, err := askOpen(path, access, disposition, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_NON_DIRECTORY_FILE)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// askStat is os.Lstat through the server.
func askStat(path string) (os.FileInfo, error) {
	h, err := openMeta(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	return f.Stat()
}

func askMkdir(path string) error {
	h, err := askOpen(path, windows.FILE_LIST_DIRECTORY, windows.FILE_CREATE, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_DIRECTORY_FILE)
	if err == nil {
		windows.CloseHandle(h)
	}
	return err
}

// askRemove is os.Remove through the server.
func askRemove(path string) error {
	h, err := openMeta(path, windows.DELETE)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	ex := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	err = windows.SetFileInformationByHandle(h, windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&ex)), 4)
	switch err {
	case windows.ERROR_INVALID_PARAMETER, windows.ERROR_INVALID_FUNCTION, windows.ERROR_NOT_SUPPORTED:
		del := uint32(1) // FILE_DISPOSITION_INFO.DeleteFile, for other file systems than NTFS
		err = windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, (*byte)(unsafe.Pointer(&del)), 4)
	}
	if err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// StatHost is os.Stat for the host's side of a bind mount, whose links were
// followed before (Resolve).
func StatHost(path string) (os.FileInfo, error) {
	if brokered(path) {
		return askStat(path)
	}
	return os.Stat(path)
}

// EmptyHostDir reports whether dir, a bind mount, has no files.
func EmptyHostDir(dir string) bool {
	if !brokered(dir) {
		return emptyDir(dir)
	}
	empty := true
	err := listDir(dir, func(string, *fullDirInfo) { empty = false })
	return err == nil && empty
}

// HostServer opens the files of bind mounts for the process of a container,
// which is not trusted: whatever it asks, it gets only what is in them, and
// only to read where they are read-only.
type HostServer struct{ roots []*hostShare }

// hostShare is a bind mount that a HostServer answers for.
type hostShare struct {
	path     string // clean, without links
	only     string // the file, for one that is a file; path is its directory
	readOnly bool
}

// NewHostServer returns a server without bind mounts; With adds them.
func NewHostServer() *HostServer { return &HostServer{} }

// With returns a server that also answers for the directory or file path.
func (s *HostServer) With(path string, readOnly bool) *HostServer {
	h := &hostShare{path: filepath.Clean(path), readOnly: readOnly}
	if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
		h.path, h.only = filepath.Dir(h.path), filepath.Base(h.path)
	}
	return &HostServer{append(slices.Clone(s.roots), h)}
}

// find returns the bind mount that path is in and its name there. With write
// it must be one that may be written.
func (s *HostServer) find(path string, write bool) (*hostShare, string, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return nil, "", windows.ERROR_ACCESS_DENIED
	}
	for _, h := range s.roots {
		rel, ok := below(h.path, path)
		if !ok || write && h.readOnly || h.only != "" && (rel == "" && write || rel != "" && !strings.EqualFold(rel, h.only)) {
			continue
		}
		// Not streams of files, and nothing that leads elsewhere (Clean
		// leaves no "..", but this is what it all depends on).
		if strings.ContainsAny(rel, ":/") || slices.Contains(strings.Split(rel, `\`), "..") {
			break
		}
		return h, rel, nil
	}
	return nil, "", windows.ERROR_ACCESS_DENIED
}

const (
	hostRead  = windows.FILE_GENERIC_READ | windows.GENERIC_READ // also listing directories
	hostWrite = hostRead | windows.FILE_GENERIC_WRITE | windows.GENERIC_WRITE | windows.DELETE
	// hostOptions are those that a process may use. Not among them:
	// FILE_OPEN_FOR_BACKUP_INTENT, which could use privileges of the server.
	hostOptions = windows.FILE_DIRECTORY_FILE | windows.FILE_NON_DIRECTORY_FILE | windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_OPEN_REPARSE_POINT
)

// Do answers r. The handle in the reply is one of this process; the caller
// hands it on.
func (s *HostServer) Do(r HostRequest) HostReply {
	a, err := s.do(r)
	if err != nil {
		var no syscall.Errno
		if !errors.As(err, &no) || no == 0 {
			no = windows.ERROR_ACCESS_DENIED
		}
		return HostReply{Err: uint32(no)}
	}
	return a
}

func (s *HostServer) do(r HostRequest) (a HostReply, err error) {
	switch r.Op {
	case "open":
		var h windows.Handle
		h, err = s.open(r)
		a.Handle = uint64(h)
		return a, err
	case "readlink":
		h, rel, err := s.find(r.Path, false)
		if err != nil {
			return a, err
		}
		root, err := os.OpenRoot(h.path)
		if err != nil {
			return a, err
		}
		defer root.Close()
		a.Text, err = root.Readlink(rel)
		return a, err
	case "rename", "link":
		from, relFrom, err := s.find(r.Path, true)
		if err != nil {
			return a, err
		}
		to, relTo, err := s.find(r.To, true)
		if err != nil {
			return a, err
		}
		if from != to || from.only != "" || relFrom == "" || relTo == "" {
			return a, windows.ERROR_ACCESS_DENIED
		}
		// os.Root keeps to the directory, whatever links are in it.
		root, err := os.OpenRoot(from.path)
		if err != nil {
			return a, err
		}
		defer root.Close()
		if r.Op == "link" {
			return a, root.Link(relFrom, relTo)
		}
		return a, root.Rename(relFrom, relTo)
	}
	return a, windows.ERROR_INVALID_FUNCTION
}

func (s *HostServer) open(r HostRequest) (windows.Handle, error) {
	write := r.Access&^hostRead != 0 || r.Disposition != windows.FILE_OPEN
	if r.Access&^hostWrite != 0 || r.Options&^hostOptions != 0 || r.Disposition > windows.FILE_MAXIMUM_DISPOSITION {
		return 0, windows.ERROR_ACCESS_DENIED
	}
	h, rel, err := s.find(r.Path, write)
	if err != nil {
		return 0, err
	}
	p, err := windows.UTF16PtrFromString(h.path)
	if err != nil {
		return 0, err
	}
	// The mount itself may be reached through links of the host; what is in
	// it may not lead out, so Windows must not follow any there.
	root, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY|windows.FILE_TRAVERSE|windows.SYNCHRONIZE, shareAll, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(root)
	name, err := windows.NewNTUnicodeString(rel)
	if err != nil {
		return 0, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{RootDirectory: root, ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	oa.Length = uint32(unsafe.Sizeof(*oa))
	var out windows.Handle
	var io windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&out, r.Access|windows.SYNCHRONIZE|windows.FILE_READ_ATTRIBUTES, oa, &io, nil,
		r.Attributes&windows.FILE_ATTRIBUTE_NORMAL, shareAll, r.Disposition, r.Options, 0, 0)
	runtime.KeepAlive(name)
	if st, ok := err.(windows.NTStatus); ok {
		return 0, st.Errno()
	}
	return out, err
}
