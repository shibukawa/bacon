package vfs

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	. "github.com/shibukawa/bacon/internal/linux"
	"golang.org/x/sys/windows"
)

// hostRoot needs no state on Windows. The links that containers make are
// reparse points of WSL, which Windows does not follow.
type hostRoot struct{}

func openHostRoot(string) *hostRoot { return nil }

func (*hostRoot) path() string { return "" }

func (*hostRoot) open(path string, flag int) (*os.File, error) { return openHost(path, flag) }

func (*hostRoot) lstat(path string) (os.FileInfo, error) {
	if brokered(path) {
		return askStat(path)
	}
	return os.Lstat(path)
}

func (*hostRoot) mkdir(path string) error {
	if brokered(path) {
		return askMkdir(path)
	}
	return os.Mkdir(path, 0o755)
}

func (*hostRoot) remove(path string) error {
	if brokered(path) {
		return askRemove(path)
	}
	return os.Remove(path)
}

func (*hostRoot) rename(from, to string) error {
	if brokered(from) {
		_, err := ask(HostRequest{Op: "rename", Path: from, To: to})
		return err
	}
	return os.Rename(from, to)
}

func (*hostRoot) link(from, to string) error {
	if brokered(from) {
		_, err := ask(HostRequest{Op: "link", Path: from, To: to})
		return err
	}
	return os.Link(from, to)
}

func (*hostRoot) readlink(path string) (string, error) {
	if brokered(path) {
		a, err := ask(HostRequest{Op: "readlink", Path: path})
		return a.Text, err
	}
	return os.Readlink(path)
}

// Reparse points of WSL.
const (
	tagLxSymlink = 0xA000001D // data: version (2), target in UTF-8
	tagLxFIFO    = 0x80000024 // no data
)

func (*hostRoot) symlink(target, path string) error {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	return makeReparse(path, tagLxSymlink, append(b, target...))
}

func (*hostRoot) mkfifo(path string) error { return makeReparse(path, tagLxFIFO, nil) }

func makeReparse(path string, tag uint32, data []byte) error {
	h, err := createReparse(path)
	if err != nil {
		return err
	}
	le := binary.LittleEndian
	b := le.AppendUint32(nil, tag)
	b = le.AppendUint32(b, uint32(len(data))) // and 16 bits reserved
	b = append(b, data...)
	var n uint32
	err = windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &b[0], uint32(len(b)), nil, 0, &n, nil)
	windows.CloseHandle(h)
	if err != nil {
		(*hostRoot)(nil).remove(path)
		return errors.Join(errors.ErrUnsupported, err)
	}
	return nil
}

func createReparse(path string) (windows.Handle, error) {
	if brokered(path) {
		return askOpen(path, windows.GENERIC_WRITE|windows.DELETE, windows.FILE_CREATE,
			windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, windows.GENERIC_WRITE|windows.DELETE, shareAll, nil, windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// readReparse returns the kind of a file made by makeReparse or WSL.
func readReparse(path string) (kind uint32, target string, err error) {
	h, err := openMeta(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return 0, "", err
	}
	defer windows.CloseHandle(h)
	b := make([]byte, windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	var n uint32
	if err := windows.DeviceIoControl(h, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &b[0], uint32(len(b)), &n, nil); err != nil {
		return 0, "", err
	}
	b = b[:n]
	if len(b) < 8 {
		return 0, "", errNoReparse
	}
	switch data := b[8:]; binary.LittleEndian.Uint32(b) {
	case tagLxSymlink:
		if len(data) > 4 {
			return S_IFLNK, string(data[4:]), nil
		}
	case tagLxFIFO:
		return S_IFIFO, "", nil
	}
	return 0, "", errNoReparse
}

const shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// openMeta opens a file or directory, not what it links to.
func openMeta(path string, access uint32) (windows.Handle, error) {
	if brokered(path) {
		return askOpen(path, access, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, access|windows.SYNCHRONIZE, shareAll, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

func (r *hostRoot) stat(path string) (*hostEntry, error) {
	fi, err := r.lstat(path)
	if err != nil {
		return nil, err
	}
	e := &hostEntry{path: path, name: guestName(filepath.Base(path)), kind: S_IFREG, state: stateOf(fi), fi: fi}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		t, err := r.readlink(path)
		if err != nil {
			return nil, err
		}
		e.kind, e.target = S_IFLNK, filepath.ToSlash(t)
		return e, nil
	case fi.IsDir():
		e.kind = S_IFDIR
	default:
		a, ok := fi.Sys().(*syscall.Win32FileAttributeData)
		if ok && a.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			if k, target, err := readReparse(path); err == nil {
				e.kind, e.target = k, target
			}
		}
	}
	e.meta = readMeta(path)
	return e, nil
}

// readDir lists a directory. Windows tells with each name nearly all there is
// to know; only files with extended attributes or reparse points have to be
// opened.
func (r *hostRoot) readDir(path string) ([]hostEntry, error) {
	var out []hostEntry
	err := listDir(path, func(name string, d *fullDirInfo) {
		if e := r.listed(path, name, d); e != nil {
			out = append(out, *e)
		}
	})
	return out, err
}

// listDir calls f for each entry of a directory.
func listDir(path string, f func(name string, d *fullDirInfo)) error {
	h, err := openMeta(path, windows.FILE_LIST_DIRECTORY)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	buf := make([]uint64, 64<<10/8)
	base := unsafe.Pointer(&buf[0])
	for {
		err := windows.GetFileInformationByHandleEx(h, windows.FileFullDirectoryInfo, (*byte)(base), uint32(len(buf)*8))
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			return nil
		}
		if err != nil {
			return &os.PathError{Op: "readdir", Path: path, Err: err}
		}
		for p := base; ; {
			d := (*fullDirInfo)(p)
			name := windows.UTF16ToString(unsafe.Slice(&d.fileName[0], d.nameLength/2))
			if name != "." && name != ".." {
				f(name, d)
			}
			if d.next == 0 {
				break
			}
			p = unsafe.Add(p, d.next)
		}
	}
}

// fullDirInfo is FILE_FULL_DIR_INFO.
type fullDirInfo struct {
	next, index                     uint32
	created, accessed, written, chg int64
	size, allocated                 int64
	attributes, nameLength, eaSize  uint32
	fileName                        [1]uint16
}

func (r *hostRoot) listed(dir, name string, d *fullDirInfo) *hostEntry {
	path := filepath.Join(dir, name)
	if d.attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		e, err := r.stat(path)
		if err != nil {
			return nil
		}
		return e
	}
	ft := windows.Filetime{LowDateTime: uint32(d.written), HighDateTime: uint32(d.written >> 32)}
	e := &hostEntry{path: path, name: guestName(name), kind: S_IFREG, state: hostState{time.Unix(0, ft.Nanoseconds()), d.size}}
	if d.attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		e.kind = S_IFDIR
	}
	if d.eaSize != 0 {
		e.meta = readMeta(path)
	}
	return e
}

func (r *hostRoot) names(path string) ([]string, error) {
	var names []string
	err := listDir(path, func(name string, _ *fullDirInfo) { names = append(names, guestName(name)) })
	return names, err
}

// ---- mode and owner ----

// The extended attributes of WSL, each a little-endian uint32.
const eaMode, eaUID, eaGID = "$LXMOD", "$LXUID", "$LXGID"

var (
	ntdll          = windows.NewLazySystemDLL("ntdll.dll")
	procNtSetEa    = ntdll.NewProc("NtSetEaFile")
	procNtQueryEa  = ntdll.NewProc("NtQueryEaFile")
	metaAttributes = eaNames(eaMode, eaUID, eaGID)
)

// eaNames makes a list of FILE_GET_EA_INFORMATION.
func eaNames(names ...string) []byte {
	var b []byte
	for i, n := range names {
		e := make([]byte, (5+len(n)+1+3)&^3)
		if i < len(names)-1 {
			binary.LittleEndian.PutUint32(e, uint32(len(e)))
		}
		e[4] = byte(len(n))
		copy(e[5:], n)
		b = append(b, e...)
	}
	return b
}

func readMeta(path string) (m hostMeta) {
	h, err := openMeta(path, windows.FILE_READ_EA)
	if err != nil {
		return m
	}
	defer windows.CloseHandle(h)
	var io windows.IO_STATUS_BLOCK
	var words [32]uint32
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(words)*4)
	st, _, _ := procNtQueryEa.Call(uintptr(h), uintptr(unsafe.Pointer(&io)), uintptr(unsafe.Pointer(&words[0])), uintptr(len(buf)), 0,
		uintptr(unsafe.Pointer(&metaAttributes[0])), uintptr(len(metaAttributes)), 0, 1)
	if uint32(st) != 0 {
		return m
	}
	le := binary.LittleEndian
	for b := buf; len(b) >= 8; {
		next, nameLen, valueLen := le.Uint32(b), int(b[5]), int(le.Uint16(b[6:]))
		if 8+nameLen+1+valueLen > len(b) {
			break
		}
		if name := string(b[8 : 8+nameLen]); valueLen == 4 {
			switch v := le.Uint32(b[8+nameLen+1:]); name {
			case eaMode:
				m.mode, m.hasMode = v, true
			case eaUID:
				m.uid, m.hasUID = v, true
			case eaGID:
				m.gid, m.hasGID = v, true
			}
		}
		if next == 0 || int(next) > len(b) {
			break
		}
		b = b[next:]
	}
	return m
}

// setMeta stores m at path, which may be open for writing as f.
func (r *hostRoot) setMeta(path string, f *os.File, m hostMeta) error {
	const size = 20 // of each entry, a FILE_FULL_EA_INFORMATION
	var words [3 * size / 4]uint32
	b := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(words)*4)
	le := binary.LittleEndian
	for i, a := range []struct {
		name  string
		value uint32
	}{{eaUID, m.uid}, {eaGID, m.gid}, {eaMode, m.mode}} {
		e := b[i*size:]
		if i < 2 {
			le.PutUint32(e, size)
		}
		e[5] = byte(len(a.name))
		le.PutUint16(e[6:], 4)
		copy(e[8:], a.name)
		le.PutUint32(e[8+len(a.name)+1:], a.value)
	}
	var h windows.Handle
	if f != nil {
		h = windows.Handle(f.Fd())
	} else {
		var err error
		if h, err = openMeta(path, windows.FILE_WRITE_EA); err != nil {
			return err
		}
		defer windows.CloseHandle(h)
	}
	var io windows.IO_STATUS_BLOCK
	st, _, _ := procNtSetEa.Call(uintptr(h), uintptr(unsafe.Pointer(&io)), uintptr(unsafe.Pointer(&words[0])), uintptr(len(b)))
	if uint32(st) != 0 {
		return windows.NTStatus(st)
	}
	return nil
}

// ---- times ----

func (*hostRoot) setTimes(path string, kind uint32, atime, mtime time.Time) error {
	h, err := openMeta(path, windows.FILE_WRITE_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return setHandleTimes(h, atime, mtime)
}

const epoch = 11644473600 // seconds from 1601, where file times start, to 1970

func setHandleTimes(h windows.Handle, atime, mtime time.Time) error {
	if atime.Unix() <= -epoch || mtime.Unix() <= -epoch {
		return EINVAL
	}
	a, m := fileTime(atime), fileTime(mtime)
	return windows.SetFileTime(h, nil, &a, &m)
}

func fileTime(t time.Time) windows.Filetime {
	v := (t.Unix()+epoch)*1e7 + int64(t.Nanosecond())/100
	return windows.Filetime{LowDateTime: uint32(v), HighDateTime: uint32(v >> 32)}
}

// fixFileTimes sets the times through the handle that the file is written
// through: otherwise Windows would stamp the file again when that is closed.
// From then on writes do not change the time, until resumeFileTimes.
func fixFileTimes(f *os.File, atime, mtime time.Time) bool {
	return setHandleTimes(windows.Handle(f.Fd()), atime, mtime) == nil
}

func resumeFileTimes(f *os.File) {
	auto := windows.Filetime{LowDateTime: 0xFFFFFFFE, HighDateTime: 0xFFFFFFFF}
	windows.SetFileTime(windows.Handle(f.Fd()), nil, &auto, &auto)
}

// ---- names ----

// Characters that Windows does not allow in names, or that mean something
// else there, are moved to a private area of Unicode, as WSL does:
// otherwise a file called "..\x" would be one outside of the mount.
const nameShift = 0xF000

func badInName(c rune) bool { return c < 0x20 || strings.ContainsRune(`"*:<>?\|`, c) }

// hostName is what the file name of the container is called on the host.
func hostName(name string) string {
	last := len(name) - 1
	if last < 0 {
		return name
	}
	// Windows drops these at the end.
	if c := name[last]; c == '.' || c == ' ' {
		return mapBad(name[:last]) + string(rune(c)+nameShift)
	}
	name = mapBad(name)
	if isDevice(name) {
		name = string(rune(name[0])+nameShift) + name[1:]
	}
	return name
}

func mapBad(name string) string {
	if strings.IndexFunc(name, badInName) < 0 {
		return name
	}
	return strings.Map(func(c rune) rune {
		if badInName(c) {
			return c + nameShift
		}
		return c
	}, name)
}

// guestName undoes hostName.
func guestName(name string) string {
	shifted := func(c rune) bool { return c > nameShift && c < nameShift+0x80 }
	if strings.IndexFunc(name, shifted) < 0 {
		return name
	}
	plain := strings.Map(func(c rune) rune {
		if shifted(c) {
			return c - nameShift
		}
		return c
	}, name)
	if hostName(plain) != name {
		return name // somebody uses these characters for something else
	}
	return plain
}

// isDevice reports whether Windows takes name for a device, in any directory.
func isDevice(name string) bool {
	base, _, _ := strings.Cut(name, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	for _, p := range []string{"COM", "LPT"} {
		if n, ok := strings.CutPrefix(base, p); ok && (len(n) == 1 && n[0] >= '0' && n[0] <= '9' || n == "¹" || n == "²" || n == "³") {
			return true
		}
	}
	return false
}
