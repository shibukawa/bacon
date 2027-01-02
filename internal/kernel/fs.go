package kernel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vfs"
)

func (t *Thread) walker() vfs.Walker {
	w := t.P.walker()
	w.Self, w.Thread, w.Caller = t.P.PID, t.TID, t
	return w
}

// Search implements vfs.Caller.
func (t *Thread) Search(dir *vfs.Inode) error { return t.access(dir, 1) }

func (t *Thread) str(addr uint64) (string, error) {
	s, err := t.P.MM.CopyInString(addr, 4096)
	if err != nil {
		if err.Error() == "ENAMETOOLONG" {
			return "", ENAMETOOLONG
		}
		return "", EFAULT
	}
	return s, nil
}

// startDir returns the directory relative paths resolve from.
func (t *Thread) startDir(dirfd int, p string) (*vfs.Inode, error) {
	if strings.HasPrefix(p, "/") || dirfd == AT_FDCWD {
		return t.P.cwd(), nil
	}
	f, err := t.FDs().Get(dirfd)
	if err != nil {
		return nil, err
	}
	defer f.DecRef()
	if f.Inode == nil || !f.Inode.IsDir() {
		return nil, ENOTDIR
	}
	return f.Inode, nil
}

func (t *Thread) lookupAt(dirfd int, p string, follow bool, flags int) (*vfs.Inode, error) {
	t.at = dirEntry{}
	if p == "" {
		if flags&AT_EMPTY_PATH == 0 {
			return nil, ENOENT
		}
		if dirfd == AT_FDCWD {
			return t.P.cwd(), nil
		}
		f, err := t.FDs().Get(dirfd)
		if err != nil {
			return nil, err
		}
		defer f.DecRef()
		if f.Inode == nil {
			// Anonymous file: synthesize an inode for stat.
			return nil, EBADF
		}
		t.at = f.at
		return f.Inode, nil
	}
	start, err := t.startDir(dirfd, p)
	if err != nil {
		return nil, err
	}
	n, dir, name, err := t.walker().LookupEntry(start, p, follow)
	t.at = dirEntry{dir, name}
	return n, err
}

func (t *Thread) parentAt(dirfd int, p string) (*vfs.Inode, string, *vfs.Inode, error) {
	if p == "" {
		return nil, "", nil, ENOENT
	}
	start, err := t.startDir(dirfd, p)
	if err != nil {
		return nil, "", nil, err
	}
	return t.walker().LookupParent(start, p)
}

func (t *Thread) absPath(dirfd int, p string) string {
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	base := ""
	if dirfd == AT_FDCWD {
		base = t.P.cwdPath(t.walker())
	} else if f, err := t.FDs().Get(dirfd); err == nil {
		base = f.Path
		f.DecRef()
	}
	return path.Join(base, p)
}

// openInode creates an open file for an inode.
func (t *Thread) openInode(n *vfs.Inode, flags int, p string) (*File, error) {
	if ref, ok := n.FileRef.(*File); ok && ref != nil {
		// Magic link to an open file (/proc/self/fd/N): reopen it.
		if ref.Inode != nil && ref.Inode.FileRef == nil && ref.Inode != n {
			return t.openInode(ref.Inode, flags, ref.Path)
		}
		return ref.IncRef(), nil
	}
	if flags&O_PATH != 0 {
		return NewFile(&pathFile{ino: n}, n, flags, p), nil
	}
	if fuseNodeOf(n) != nil && (n.IsDir() || n.IsReg()) {
		return t.fuseOpen(n, flags, p)
	}
	switch n.Mode & S_IFMT {
	case S_IFDIR:
		if flags&O_ACCMODE != O_RDONLY {
			return nil, EISDIR
		}
		if n.GenDir != nil {
			n.Names() // refresh
		}
		return NewFile(&dirFile{ino: n}, n, flags, p), nil
	case S_IFREG:
		if n.Gen != nil {
			return NewFile(&genFile{ino: n, data: n.Gen()}, n, flags, p), nil
		}
		if n.Dev != nil { // /proc/PID/mem
			ops, err := n.Dev.Open(flags)
			if err != nil {
				return nil, err
			}
			return NewFile(ops.(FileOps), n, flags, p), nil
		}
		if n.Data == nil {
			return nil, ENXIO
		}
		if flags&O_PATH != 0 {
			return NewFile(&regFile{ino: n}, n, flags, p), nil
		}
		write := flags&O_ACCMODE != O_RDONLY
		var w vfs.WritableData
		if write {
			// Not a program that runs (ETXTBSY), before it is emptied.
			if err := n.GetWrite(); err != nil {
				return nil, err
			}
			var err error
			if flags&O_TRUNC != 0 {
				w, err = n.WritableEmpty()
			} else {
				w, err = n.Writable()
			}
			if err != nil {
				n.PutWrite()
				return nil, err
			}
		}
		release, err := n.Open(write)
		if err != nil {
			if write {
				n.PutWrite()
			}
			return nil, err
		}
		if write {
			hostRelease := release
			release = func() {
				hostRelease()
				n.PutWrite()
			}
		}
		// An open conflicts with a write lease, one to write with any.
		if err := t.breakLeases(n, write, flags&O_NONBLOCK != 0); err != nil {
			release()
			return nil, err
		}
		unopen := n.NoteOpen()
		hostRelease := release
		release = func() {
			hostRelease()
			unopen()
		}
		if write && flags&O_TRUNC != 0 {
			w.Truncate(0)
			t.P.k.fileTruncated(n, 0)
			n.Mtime = time.Now()
		}
		return NewFile(&regFile{ino: n, release: release}, n, flags, p), nil
	case S_IFCHR:
		ops, err := t.openDevice(n, flags)
		if err != nil {
			return nil, err
		}
		return NewFile(ops, n, flags, p), nil
	case S_IFBLK:
		ops, err := t.openBlock(n, flags)
		if err != nil {
			return nil, err
		}
		return NewFile(ops, n, flags, p), nil
	case S_IFIFO:
		return openFifo(t, n, flags, p)
	case S_IFSOCK:
		return nil, ENXIO
	case S_IFLNK:
		return nil, ELOOP
	}
	return nil, ENXIO
}

func (t *Thread) openDevice(n *vfs.Inode, flags int) (FileOps, error) {
	if n.Dev != nil {
		ops, err := n.Dev.Open(flags)
		if err != nil {
			return nil, err
		}
		return devFile{ops.(FileOps), n}, nil
	}
	major, minor := vfs.DevMajorMinor(n.Rdev)
	if ops, ok := t.openBinder(major, minor); ok {
		return devFile{ops, n}, nil
	}
	if major == 10 && minor == ashmemMinor && t.P.k.Android {
		return devFile{t.P.k.openAshmem(), n}, nil
	}
	if major == 10 && minor == goldfishASMinor && t.P.k.Android {
		return devFile{t.P.k.openGoldfishAS(), n}, nil
	}
	if major == 10 && minor == fuseMinor && t.P.k.hasFuse() {
		return devFile{&fuseDev{k: t.P.k}, n}, nil
	}
	if major == hvcMajor && minor == gnssMinor && t.P.k.gnss != nil {
		return devFile{t.P.k.openGNSS(), n}, nil
	}
	if major == dmaHeapMajor && int(minor) < len(dmaHeapNames) && t.P.k.Android {
		return devFile{&dmaHeapFile{k: t.P.k}, n}, nil
	}
	switch {
	case major == 1 && minor == kmsgMinor && t.P.k.kmsg != nil:
		return devFile{t.P.k.openKmsg(), n}, nil
	case major == 1 && minor == 3:
		return devFile{devNull{}, n}, nil
	case major == 10 && minor == loopCtlMinor && t.P.k.Privileged:
		return devFile{loopControl{k: t.P.k}, n}, nil
	case major == 1 && minor == 5:
		return devFile{devZero{}, n}, nil
	case major == 1 && minor == 7:
		return devFile{devFull{}, n}, nil
	case major == 1 && (minor == 8 || minor == 9):
		return devFile{devRandom{}, n}, nil
	case major == 10 && minor == dxgMinor && t.P.k.GPU && dxgSupported:
		return devFile{newDxgFile(), n}, nil
	case major == drmMajor && (minor == cardMinor || minor == renderMinor && t.P.k.GPU && t.P.k.gpuMinor() != renderMinor) && t.P.k.kms != nil:
		ops, err := t.P.k.openCard()
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == inputMajor && t.P.k.inputs != nil:
		ops, err := t.P.k.openInput(minor)
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == drmMajor && minor == t.P.k.gpuMinor() && t.P.k.GPU:
		ops, err := t.P.k.openRenderNode()
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == videoMajor && minor < camMaxCameras && len(t.P.k.cams) > 0:
		ops, err := t.P.k.openCamera(minor)
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == videoMajor && t.P.k.video != nil:
		ops, err := t.P.k.openVideo(minor)
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == 5 && minor == 2:
		ops, err := t.openPtmx()
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == sndMajor && t.P.k.snd != nil:
		ops, err := t.P.k.snd.openDevice(minor)
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == ptsDev:
		tty := t.P.k.ptys.get(int(minor))
		if tty == nil {
			return nil, EIO
		}
		ops, err := t.openTTY(tty, flags)
		if err != nil {
			return nil, err
		}
		return devFile{ops, n}, nil
	case major == 5 && (minor == 0 || minor == 1):
		if tty := t.P.ctty.Load(); tty != nil {
			ops, err := t.openTTY(tty, flags|O_NOCTTY)
			if err != nil {
				return nil, err
			}
			return devFile{ops, n}, nil
		}
		if major == 5 && minor == 1 {
			return devFile{devNull{}, n}, nil
		}
		return nil, ENXIO
	}
	t.P.k.Unsupported("device " + itoa(int(major)) + ":" + itoa(int(minor)))
	return nil, ENXIO
}

type pathFile struct {
	fileBase
	ino *vfs.Inode
}

func (p *pathFile) Read(*Thread, *File, []byte) (int, error)  { return 0, EBADF }
func (p *pathFile) Write(*Thread, *File, []byte) (int, error) { return 0, EBADF }
func (p *pathFile) Stat(*File) (Stat, error)                  { return inodeStat(p.ino), nil }

func (t *Thread) creds() (uint32, uint32) { return t.P.Creds.FSUID, t.P.Creds.FSGID }

// access checks the permission bits of n.
func (t *Thread) access(n *vfs.Inode, want uint32) error {
	if fn := fuseNodeOf(n); fn != nil && fn.c.defaultPerms {
		if err := t.fuseRevalidate(n); err != nil {
			return err
		}
	}
	return t.fsCreds().access(n, want)
}

// fsCreds are the credentials that count for files.
func (t *Thread) fsCreds() *Creds {
	if t.as != nil {
		return t.as
	}
	return &t.P.Creds
}

// capable reports whether the process has the capability c.
func (t *Thread) capable(c int) bool { return t.P.Creds.effective.has(c) }

// mayCreate checks that entries can be added to dir.
func (t *Thread) mayCreate(dir *vfs.Inode) error {
	if dir.ReadOnly() {
		return EROFS
	}
	return t.access(dir, 3)
}

// mayDelete checks that the entry child of dir can be removed or renamed.
func (t *Thread) mayDelete(dir, child *vfs.Inode) error {
	if err := t.mayCreate(dir); err != nil {
		return err
	}
	if dir.Mode&0o1000 != 0 { // sticky
		if uid, _ := t.creds(); child.UID != uid && dir.UID != uid && !t.capable(capFOwner) {
			return EPERM
		}
	}
	return nil
}

// mayTouch checks a change of the times of n. Who may write to a file may
// also set them to the current time.
func (t *Thread) mayTouch(n *vfs.Inode, now bool) error {
	if t.P.Creds.owns(n) {
		return nil
	}
	if now {
		return t.access(n, 2)
	}
	return EPERM
}

func (t *Thread) sysOpenat(dirfd int, pathname uint64, flags int, mode uint32) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	f, err := t.openAt(dirfd, p, flags, mode)
	if err != nil {
		return errno(err)
	}
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

// openAt opens or creates a file.
func (t *Thread) openAt(dirfd int, p string, flags int, mode uint32) (*File, error) {
	f, created, err := t.openPath(dirfd, p, flags, mode)
	if err == nil && created {
		f.created = true
	}
	if err != nil || flags&O_PATH != 0 || f.Inode == nil || f.k != nil {
		return f, err
	}
	f.k, f.at = t.P.k, t.at
	if created {
		f.k.entryEvent(f.at.dir, f.at.name, f.Inode, IN_CREATE)
	} else if flags&O_TRUNC != 0 && f.Writable() && f.Inode.IsReg() {
		f.k.fileEvent(f.Inode, f.at, IN_MODIFY)
	}
	f.k.fileEvent(f.Inode, f.at, IN_OPEN)
	return f, nil
}

// openPath does the work of openAt. It leaves the entry of the file in t.at.
func (t *Thread) openPath(dirfd int, p string, flags int, mode uint32) (f *File, created bool, err error) {
	t.at = dirEntry{}
	if p == "" {
		return nil, false, ENOENT
	}
	abs := t.absPath(dirfd, p)
	if flags&O_TMPFILE == O_TMPFILE {
		dir, err := t.lookupAt(dirfd, p, true, 0)
		if err != nil {
			return nil, false, err
		}
		if !dir.IsDir() {
			return nil, false, ENOTDIR
		}
		if err := t.mayCreate(dir); err != nil {
			return nil, false, err
		}
		if fuseNodeOf(dir) != nil {
			return nil, false, EOPNOTSUPP
		}
		uid, gid := t.creds()
		n := vfs.NewInode(dir.FS, S_IFREG|mode&0o7777&^t.P.FS.Umask)
		n.UID, n.GID = uid, gid
		n.Data = &vfs.MemData{}
		n.Nlink = 0
		t.at = dirEntry{}
		return NewFile(&regFile{ino: n}, n, flags, abs+"/#tmpfile"), false, nil
	}
	if flags&O_CREAT != 0 {
		dir, name, child, err := t.parentAt(dirfd, p)
		if err != nil {
			return nil, false, err
		}
		t.at = dirEntry{dir, name}
		if child != nil && child.IsSymlink() && flags&O_EXCL == 0 && flags&O_NOFOLLOW == 0 {
			// Follow the link for creation. The text of a magic link
			// (/proc/self/fd/N, e.g. "pipe:[stdout]") is not a path.
			var target *vfs.Inode
			var err error
			if child.Magic != nil {
				t.at = dirEntry{}
				if target, err = t.walker().FollowMagic(child); err != nil {
					return nil, false, err
				}
			} else {
				target, t.at.dir, t.at.name, err = t.walker().LookupEntry(dir, child.Link(), true)
			}
			if err == nil {
				child = target
			} else if err == ENOENT {
				tp := child.Link()
				if !strings.HasPrefix(tp, "/") {
					tp = path.Join(t.walker().Path(dir), tp)
				}
				return t.openPath(AT_FDCWD, tp, flags, mode)
			} else {
				return nil, false, err
			}
		}
		if child != nil {
			if flags&O_EXCL != 0 {
				return nil, false, EEXIST
			}
			if child.IsDir() {
				return nil, false, EISDIR
			}
			if err := t.checkOpenPerm(child, flags); err != nil {
				return nil, false, err
			}
			f, err = t.openInode(child, flags, abs)
			if err == ENOENT && stale(dir, name, child) {
				return t.openPath(dirfd, p, flags, mode)
			}
			return f, false, err
		}
		if strings.HasSuffix(p, "/") {
			return nil, false, EISDIR
		}
		if err := t.access(dir, 2|1); err != nil {
			return nil, false, err
		}
		if fuseNodeOf(dir) != nil {
			f, err := t.fuseCreate(dir, name, flags, S_IFREG|mode&0o7777&^t.P.FS.Umask, abs)
			if err == EEXIST && flags&O_EXCL == 0 {
				return t.openPath(dirfd, p, flags&^O_CREAT, mode) // made meanwhile
			}
			return f, err == nil, err
		}
		uid, gid := t.creds()
		if dir.Mode&0o2000 != 0 {
			gid = dir.GID
		}
		if mode&(S_ISGID|0o010) == S_ISGID|0o010 && !t.P.Creds.inGroup(gid) && !t.capable(capFSetID) {
			mode &^= S_ISGID
		}
		n, err := dir.Create(name, S_IFREG|mode&0o7777&^t.P.FS.Umask, uid, gid)
		if err == EEXIST && flags&O_EXCL == 0 && dir.Child(name) != nil {
			// Made on the host meanwhile (by another container, say), and
			// taken in by Create: open it.
			return t.openPath(dirfd, p, flags, mode)
		}
		if err != nil {
			return nil, false, err
		}
		f, err = t.openInode(n, flags&^O_TRUNC, abs)
		return f, true, err
	}
	n, err := t.lookupAt(dirfd, p, flags&O_NOFOLLOW == 0, 0)
	if err != nil {
		return nil, false, err
	}
	if n.IsSymlink() {
		if flags&O_PATH != 0 {
			return NewFile(&pathFile{ino: n}, n, flags, abs), false, nil
		}
		return nil, false, ELOOP
	}
	if flags&O_DIRECTORY != 0 && !n.IsDir() {
		return nil, false, ENOTDIR
	}
	if flags&O_PATH == 0 {
		if err := t.checkOpenPerm(n, flags); err != nil {
			return nil, false, err
		}
	}
	if n.FS != procFS && (flags&O_PATH != 0 || strings.HasPrefix(abs, "/proc/")) {
		// The path of what the symbolic links led to, which
		// /proc/self/fd/N reads as on Linux: bionic's realpath opens with
		// O_PATH and reads it, and Android's linker took
		// /proc/self/exe for the path of the program, which no section
		// of its configuration was for.
		if real := t.resolvedPath(dirfd, p, n); real != "" && !strings.HasPrefix(abs, "/apex/") {
			abs = t.underApex(real, n)
		}

	}
	f, err = t.openInode(n, flags, abs)
	if err == ENOENT && n.Host != "" {
		if dir, name, child, perr := t.parentAt(dirfd, p); perr == nil && child == n && stale(dir, name, n) {
			return t.openPath(dirfd, p, flags, mode)
		}
	}
	return f, false, err
}

// stale reports whether the host file of n, name in dir, was gone when it
// was opened because the entry no longer is n on the host: another container
// or a host program removed or replaced it, and the host watcher has not
// told yet. It brings the entry up to date, so that looking again finds
// what is there now.
func stale(dir *vfs.Inode, name string, n *vfs.Inode) bool {
	if n.Host == "" || !dir.HasEntry(name, n) {
		return false
	}
	dir.Recheck(name)
	return !dir.HasEntry(name, n)
}

func (t *Thread) checkOpenPerm(n *vfs.Inode, flags int) error {
	if n.FileRef != nil {
		return nil // magic link to an already open file (/proc/self/fd/N)
	}
	if n.Guard != nil {
		if err := n.Guard(t); err != nil {
			return err
		}
	}
	var want uint32
	switch flags & O_ACCMODE {
	case O_RDONLY:
		want = 4
	case O_WRONLY:
		want = 2
	default:
		want = 6
	}
	if flags&O_TRUNC != 0 {
		want |= 2
	}
	if n.IsDir() {
		want &= 4
	}
	if want&2 != 0 && n.IsReg() && n.ReadOnly() {
		return EROFS
	}
	return t.access(n, want)
}

// segvTrace prints where guest code got SIGSEGV or aborted, with
// BACON_TRACE_SEGV (arm64): for programs whose own crash reports do not come
// (Android's crash_dump). It also tells failed binder transactions and
// descriptors closed twice.
var segvTrace = os.Getenv("BACON_TRACE_SEGV") != ""

// closers are, with BACON_TRACE_SEGV, where each descriptor was last
// closed: for programs that find theirs closed under them (fdsan).
var closers sync.Map // [2]any{*FDTable, fd} -> []string

func (t *Thread) sysClose(fd int) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		if segvTrace && err == EBADF {
			fmt.Fprintf(os.Stderr, "bacon: EBADF close(%d) in %d/%d (%s): %v\n", fd, t.P.PID, t.TID, t.comm(), t.backtrace(8))
			if c, ok := closers.Load([2]any{t.FDs(), fd}); ok {
				fmt.Fprintf(os.Stderr, "bacon:   last closed by %v\n", c)
			}
		}
		return errno(err)
	}
	if segvTrace {
		closers.Store([2]any{t.FDs(), fd}, append([]string{fmt.Sprintf("%d/%d %s", t.P.PID, t.TID, t.comm())}, t.backtrace(8)...))
	}
	err = t.FDs().Close(fd)
	if s, ok := f.Ops.(*socket); ok && err == nil && f.refs.Load() == 1 {
		t.lingerClose(s, f.NonBlock()) // the last descriptor
	}
	f.DecRef()
	return errno(err)
}

func (t *Thread) getFile(fd int) (*File, error) { return t.FDs().Get(fd) }

// getIOFile is getFile for the calls that an O_PATH descriptor cannot make
// (Linux's fdget rather than fdget_raw): they fail with EBADF.
func (t *Thread) getIOFile(fd int) (*File, error) {
	f, err := t.FDs().Get(fd)
	if err == nil && f.Flags()&O_PATH != 0 {
		f.DecRef()
		return nil, EBADF
	}
	return f, err
}

const maxIO = 1 << 30

// scratchSize is the largest transfer that ioBuf serves from Thread.scratch.
const scratchSize = 64 << 10

// ioBuf returns a buffer of n bytes for a read or write of f. For a regular
// file it comes from a pool, to go back with putIOBuf(bp) when the call
// returns: what reads and writes it is done then. (Each thread kept one of
// its own: Android's hundreds of threads held 40 MB of them.) Other files
// (sockets, pipes, devices) may still use the buffer after an interrupted
// call, and get their own (bp nil).
func (t *Thread) ioBuf(f *File, n uint64) (b []byte, bp *[]byte) {
	if n > scratchSize || !isRegular(f) {
		return make([]byte, n), nil
	}
	bp = ioBufs.Get().(*[]byte)
	return (*bp)[:n], bp
}

// errCopyIn is a write's failed copy of what to write (EFAULT).
var errCopyIn = errors.New("copy in")

var ioBufs = sync.Pool{New: func() any { b := make([]byte, scratchSize); return &b }}

// putIOBuf gives back a buffer of ioBuf.
func putIOBuf(bp *[]byte) {
	if bp != nil {
		ioBufs.Put(bp)
	}
}

func (t *Thread) sysRead(fd int, buf, count uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Readable() {
		return errno(EBADF)
	}
	if count > maxIO {
		count = maxIO
	}
	if d := fuseDevOf(f); d != nil {
		// A FUSE daemon's read is one request, which may be longer than
		// the 1 MiB of the others' reads (max_write and its header); the
		// size it is checked by is what is asked.
		b := make([]byte, min(count, fuseMaxMessage))
		n, err := d.read(t, f, b, int(count))
		if err != nil {
			return errno(err)
		}
		if t.P.MM.CopyOut(buf, b[:n]) != nil {
			return errno(EFAULT)
		}
		return uint64(n)
	}
	b, bp := t.ioBuf(f, min(count, 1<<20))
	defer putIOBuf(bp)
	total := uint64(0)
	for {
		n, err := f.Ops.Read(t, f, b[:min(uint64(len(b)), count-total)])
		if n > 0 {
			if e := t.P.MM.CopyOut(buf+total, b[:n]); e != nil {
				return errno(EFAULT)
			}
			total += uint64(n)
		}
		if err != nil {
			if total > 0 {
				return total
			}
			return errno(err)
		}
		// Only regular files are worth looping on (pipes return what they have).
		if n == 0 || total >= count || !isRegular(f) || n < len(b) {
			return total
		}
	}
}

func isRegular(f *File) bool {
	_, ok := f.Ops.(*regFile)
	return ok
}

func (t *Thread) sysWrite(fd int, buf, count uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Writable() {
		return errno(EBADF)
	}
	if count > maxIO {
		count = maxIO
	}
	total := uint64(0)
	for total < count {
		chunk := min(count-total, 1<<20)
		b, bp := t.ioBuf(f, chunk)
		err := t.P.MM.CopyIn(buf+total, b)
		var n int
		if err == nil {
			n, err = f.Ops.Write(t, f, b)
		} else {
			err = errCopyIn
		}
		putIOBuf(bp)
		if err == errCopyIn {
			if total > 0 {
				return total
			}
			return errno(EFAULT)
		}
		total += uint64(n)
		if err != nil {
			if total > 0 {
				return total
			}
			return errno(err)
		}
		if n < len(b) {
			break
		}
	}
	return total
}

func (t *Thread) readIovec(iov uint64, cnt int) ([][2]uint64, error) {
	if cnt < 0 || cnt > 1024 {
		return nil, EINVAL
	}
	b := make([]byte, 16*cnt)
	if err := t.P.MM.CopyIn(iov, b); err != nil {
		return nil, EFAULT
	}
	v := make([][2]uint64, cnt)
	for i := range v {
		v[i] = [2]uint64{binary.LittleEndian.Uint64(b[16*i:]), binary.LittleEndian.Uint64(b[16*i+8:])}
		if int64(v[i][1]) < 0 { // more than ssize_t holds
			return nil, EINVAL
		}
	}
	return v, nil
}

// gather copies in the buffers of vec, at most limit bytes in all: as with
// MAX_RW_COUNT of Linux, a longer request is cut short, not refused. The
// lengths come from the guest, so the sum is taken before anything is
// allocated.
func (t *Thread) gather(vec [][2]uint64, limit uint64) ([]byte, error) {
	var total uint64
	for _, v := range vec {
		total = min(total+v[1], limit) // v[1] < 1<<63 and total <= limit
	}
	out := make([]byte, 0, total)
	for _, v := range vec {
		n := min(v[1], total-uint64(len(out)))
		if n == 0 {
			continue
		}
		out = out[:len(out)+int(n)]
		if err := t.P.MM.CopyIn(v[0], out[len(out)-int(n):]); err != nil {
			return nil, EFAULT
		}
	}
	return out, nil
}

func (t *Thread) sysReadv(fd int, iov uint64, cnt int, off int64, positioned bool) uint64 {
	vec, err := t.readIovec(iov, cnt)
	if err != nil {
		return errno(err)
	}
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Readable() {
		return errno(EBADF)
	}
	var total uint64
	for _, v := range vec {
		if v[1] == 0 {
			continue
		}
		b := make([]byte, min(v[1], maxIO))
		var n int
		if positioned {
			n, err = f.Ops.Pread(t, f, b, off+int64(total))
		} else {
			n, err = f.Ops.Read(t, f, b)
		}
		if n > 0 {
			if e := t.P.MM.CopyOut(v[0], b[:n]); e != nil {
				return errno(EFAULT)
			}
			total += uint64(n)
		}
		if err != nil {
			if total > 0 {
				return total
			}
			return errno(err)
		}
		if n < len(b) {
			break
		}
	}
	return total
}

func (t *Thread) sysWritev(fd int, iov uint64, cnt int, off int64, positioned bool) uint64 {
	vec, err := t.readIovec(iov, cnt)
	if err != nil {
		return errno(err)
	}
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Writable() {
		return errno(EBADF)
	}
	// Gather into one buffer so pipe/tty writes stay atomic.
	all, err := t.gather(vec, maxIO)
	if err != nil {
		return errno(err)
	}
	var n int
	if positioned {
		n, err = f.Ops.Pwrite(t, f, all, off)
	} else {
		n, err = f.Ops.Write(t, f, all)
	}
	if err != nil && n == 0 {
		return errno(err)
	}
	return uint64(n)
}

// sysPwritev2 is pwritev2, with the RWF flags.
func (t *Thread) sysPwritev2(fd int, iov uint64, cnt int, off int64, flags uint64) uint64 {
	const dsync, sync, app = 2, 4, 0x10
	if flags&^0x1f != 0 {
		return errno(EOPNOTSUPP)
	}
	cur := off == -1
	if flags&app != 0 {
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		st, err := f.Ops.Stat(f)
		f.DecRef()
		if err != nil {
			return errno(err)
		}
		off, cur = st.Size, false
	}
	r := t.sysWritev(fd, iov, cnt, max(off, 0), !cur)
	if int64(r) >= 0 && flags&(dsync|sync) != 0 {
		if err := t.sysFsync(fd); err != nil {
			return errno(err)
		}
	}
	return r
}

func (t *Thread) sysPread(fd int, buf, count uint64, off int64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Readable() {
		return errno(EBADF)
	}
	b, bp := t.ioBuf(f, min(count, maxIO))
	defer putIOBuf(bp)
	n, err := f.Ops.Pread(t, f, b, off)
	if err != nil {
		return errno(err)
	}
	if err := t.P.MM.CopyOut(buf, b[:n]); err != nil {
		return errno(EFAULT)
	}
	return uint64(n)
}

func (t *Thread) sysPwrite(fd int, buf, count uint64, off int64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !f.Writable() {
		return errno(EBADF)
	}
	b, bp := t.ioBuf(f, min(count, maxIO))
	defer putIOBuf(bp)
	if err := t.P.MM.CopyIn(buf, b); err != nil {
		return errno(EFAULT)
	}
	n, err := f.Ops.Pwrite(t, f, b, off)
	if err != nil {
		return errno(err)
	}
	return uint64(n)
}

func (t *Thread) sysLseek(fd int, off int64, whence int) uint64 {
	f, err := t.getIOFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	n, err := f.Ops.Seek(f, off, whence)
	if err != nil {
		return errno(err)
	}
	return uint64(n)
}

func (t *Thread) statAt(dirfd int, p string, flags int) (Stat, error) {
	if p == "" && flags&AT_EMPTY_PATH != 0 && dirfd != AT_FDCWD {
		f, err := t.getFile(dirfd)
		if err != nil {
			return Stat{}, err
		}
		defer f.DecRef()
		if err := t.fuseRevalidate(f.Inode); err != nil {
			return Stat{}, err
		}
		return f.Ops.Stat(f)
	}
	n, err := t.lookupAt(dirfd, p, flags&AT_SYMLINK_NOFOLLOW == 0, flags)
	if err != nil {
		return Stat{}, err
	}
	if ref, ok := n.FileRef.(*File); ok && ref != nil {
		return ref.Ops.Stat(ref)
	}
	if err := t.fuseRevalidate(n); err != nil {
		return Stat{}, err
	}
	return inodeStat(n), nil
}

func (t *Thread) sysFstat(fd int, buf uint64) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if err := t.fuseRevalidate(f.Inode); err != nil {
		return errno(err)
	}
	s, err := f.Ops.Stat(f)
	if err != nil {
		return errno(err)
	}
	return errno(t.P.MM.CopyOut(buf, encodeStat(s)))
}

func (t *Thread) sysNewfstatat(dirfd int, pathname, buf uint64, flags int) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	s, err := t.statAt(dirfd, p, flags)
	if err != nil {
		return errno(err)
	}
	return errno(t.P.MM.CopyOut(buf, encodeStat(s)))
}

func (t *Thread) sysStatx(dirfd int, pathname uint64, flags int, mask uint32, buf uint64) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	s, err := t.statAt(dirfd, p, flags)
	if err != nil {
		return errno(err)
	}
	b := make([]byte, 256)
	le := binary.LittleEndian
	le.PutUint32(b[0:], 0x7FF) // STATX_BASIC_STATS | BTIME
	le.PutUint32(b[4:], uint32(s.Blksize))
	le.PutUint32(b[16:], s.Nlink)
	le.PutUint32(b[20:], s.UID)
	le.PutUint32(b[24:], s.GID)
	le.PutUint16(b[28:], uint16(s.Mode))
	le.PutUint64(b[32:], s.Ino)
	le.PutUint64(b[40:], uint64(s.Size))
	le.PutUint64(b[48:], uint64(s.Blocks))
	ts := func(off int, ns int64) {
		le.PutUint64(b[off:], uint64(ns/1e9))
		le.PutUint32(b[off+8:], uint32(ns%1e9))
	}
	ts(64, s.Atime)
	ts(80, s.Mtime)
	ts(96, s.Ctime)
	ts(112, s.Mtime)
	rmaj, rmin := vfs.DevMajorMinor(s.Rdev)
	dmaj, dmin := vfs.DevMajorMinor(s.Dev)
	le.PutUint32(b[128:], rmaj)
	le.PutUint32(b[132:], rmin)
	le.PutUint32(b[136:], dmaj)
	le.PutUint32(b[140:], dmin)
	return errno(t.P.MM.CopyOut(buf, b))
}

func direntType(mode uint32) byte {
	switch mode & S_IFMT {
	case S_IFDIR:
		return 4
	case S_IFREG:
		return 8
	case S_IFLNK:
		return 10
	case S_IFCHR:
		return 2
	case S_IFBLK:
		return 6
	case S_IFIFO:
		return 1
	case S_IFSOCK:
		return 12
	}
	return 0
}

func (t *Thread) sysGetdents64(fd int, buf uint64, count uint64) uint64 {
	return t.getdents(fd, buf, count, false)
}

// getdents fills linux_dirent64 records, or the legacy linux_dirent layout
// (d_type stored in the last byte of the record) when legacy is set.
func (t *Thread) getdents(fd int, buf uint64, count uint64, legacy bool) uint64 {
	f, err := t.getIOFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if d, ok := f.Ops.(*fuseDir); ok {
		return t.fuseGetdents(f, d, buf, count, legacy)
	}
	d, ok := f.Ops.(*dirFile)
	if !ok {
		return errno(ENOTDIR)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dirNames == nil || f.Off == 0 {
		f.dirNames = append([]string{".", ".."}, d.ino.Names()...)
	}
	ents := d.ino.Entries()
	count = uint64(uint32(count)) // an unsigned int in Linux
	// The records are no more than the directory has, whatever count says:
	// what is beyond a usual buffer is allocated as it is filled.
	out := make([]byte, 0, min(count, 64<<10))
	for int(f.Off) < len(f.dirNames) {
		name := f.dirNames[f.Off]
		var ino uint64
		var typ byte
		switch name {
		case ".":
			ino, typ = d.ino.Ino, 4
		case "..":
			ino, typ = d.ino.Ino, 4
			if d.ino.Parent != nil {
				ino = d.ino.Parent.Ino
			}
		default:
			c := ents[name]
			if c == nil {
				f.Off++
				continue
			}
			ino, typ = c.Ino, direntType(c.Mode)
		}
		reclen := (19 + len(name) + 1 + 7) &^ 7
		if legacy {
			reclen = (18 + len(name) + 2 + 7) &^ 7
		}
		if len(out)+reclen > int(count) {
			if len(out) == 0 {
				return errno(EINVAL)
			}
			break
		}
		out = append(out, make([]byte, reclen)...)
		rec := out[len(out)-reclen:]
		binary.LittleEndian.PutUint64(rec[0:], ino)
		binary.LittleEndian.PutUint64(rec[8:], uint64(f.Off+1))
		binary.LittleEndian.PutUint16(rec[16:], uint16(reclen))
		if legacy {
			copy(rec[18:], name)
			rec[reclen-1] = typ
		} else {
			rec[18] = typ
			copy(rec[19:], name)
		}
		f.Off++
	}
	if err := t.P.MM.CopyOut(buf, out); err != nil {
		return errno(EFAULT)
	}
	return uint64(len(out))
}

func (t *Thread) sysGetcwd(buf, size uint64) uint64 {
	p := t.P.cwdPath(t.walker())
	if uint64(len(p)+1) > size {
		return errno(ERANGE)
	}
	if err := t.P.MM.CopyOut(buf, append([]byte(p), 0)); err != nil {
		return errno(EFAULT)
	}
	return uint64(len(p) + 1)
}

func (t *Thread) sysChdir(pathname uint64) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	n, err := t.lookupAt(AT_FDCWD, p, true, 0)
	if err != nil {
		return errno(err)
	}
	if !n.IsDir() {
		return errno(ENOTDIR)
	}
	if err := t.access(n, 1); err != nil {
		return errno(err)
	}
	t.P.FS.mu.Lock()
	t.P.FS.Cwd = n
	t.P.FS.mu.Unlock()
	return 0
}

func (t *Thread) sysFchdir(fd int) uint64 {
	f, err := t.getFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if f.Inode == nil || !f.Inode.IsDir() {
		return errno(ENOTDIR)
	}
	if err := t.access(f.Inode, 1); err != nil {
		return errno(err)
	}
	t.P.FS.mu.Lock()
	t.P.FS.Cwd = f.Inode
	t.P.FS.mu.Unlock()
	return 0
}

func (t *Thread) sysChroot(pathname uint64) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	n, err := t.lookupAt(AT_FDCWD, p, true, 0)
	if err != nil {
		return errno(err)
	}
	if !n.IsDir() {
		return errno(ENOTDIR)
	}
	if err := t.access(n, 1); err != nil {
		return errno(err)
	}
	if !t.capable(capSysChroot) {
		return errno(EPERM)
	}
	t.P.FS.mu.Lock()
	t.P.FS.Root = n
	t.P.FS.mu.Unlock()
	return 0
}

func (t *Thread) sysMkdirat(dirfd int, pathname uint64, mode uint32) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	dir, name, child, err := t.parentAt(dirfd, p)
	if err != nil {
		return errno(err)
	}
	if child != nil {
		return errno(EEXIST)
	}
	if err, ok := t.cgroupMkdir(dir, name); ok {
		if err != nil {
			return errno(err)
		}
		return 0
	}
	if err := t.mayCreate(dir); err != nil {
		return errno(err)
	}
	if fuseNodeOf(dir) != nil {
		n, err := t.fuseMkdir(dir, name, mode&0o1777&^t.P.FS.Umask)
		if err != nil {
			return errno(err)
		}
		t.P.k.entryEvent(dir, name, n, IN_CREATE)
		return 0
	}
	uid, gid := t.creds()
	m := mode & 0o7777 &^ t.P.FS.Umask
	if dir.Mode&0o2000 != 0 {
		gid = dir.GID
		m |= 0o2000
	}
	n, err := dir.Create(name, S_IFDIR|m, uid, gid)
	if err != nil {
		return errno(err)
	}
	t.P.k.entryEvent(dir, name, n, IN_CREATE)
	return 0
}

func (t *Thread) sysMknodat(dirfd int, pathname uint64, mode uint32, dev uint64) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	dir, name, child, err := t.parentAt(dirfd, p)
	if err != nil {
		return errno(err)
	}
	if child != nil {
		return errno(EEXIST)
	}
	typ := mode & S_IFMT
	if typ == 0 {
		typ = S_IFREG
	}
	uid, gid := t.creds()
	switch typ {
	case S_IFREG, S_IFIFO, S_IFSOCK:
	case S_IFCHR, S_IFBLK:
		if !t.capable(capMknod) {
			return errno(EPERM)
		}
	default:
		return errno(EINVAL)
	}
	if err := t.mayCreate(dir); err != nil {
		return errno(err)
	}
	if fuseNodeOf(dir) != nil {
		n, err := t.fuseMknod(dir, name, typ|mode&0o7777&^t.P.FS.Umask, dev)
		if err != nil {
			return errno(err)
		}
		t.P.k.entryEvent(dir, name, n, IN_CREATE)
		return 0
	}
	n, err := dir.Create(name, typ|mode&0o7777&^t.P.FS.Umask, uid, gid)
	if err != nil {
		return errno(err)
	}
	n.Rdev = dev
	t.P.k.entryEvent(dir, name, n, IN_CREATE)
	return 0
}

func (t *Thread) sysUnlinkat(dirfd int, pathname uint64, flags int) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	dir, name, child, err := t.parentAt(dirfd, p)
	if err != nil {
		return errno(err)
	}
	if child == nil {
		return errno(ENOENT)
	}
	if name == "." || name == ".." {
		return errno(EINVAL)
	}
	if err := t.mayDelete(dir, child); err != nil {
		return errno(err)
	}
	if flags&AT_REMOVEDIR != 0 {
		if err, ok := t.cgroupRmdir(dir, name); ok {
			if err != nil {
				return errno(err)
			}
			return 0
		}
		if fuseNodeOf(dir) != nil {
			if !child.IsDir() {
				return errno(ENOTDIR)
			}
			if c := dir.Cached(name); c != nil && c.Mounted != nil {
				return errno(EBUSY)
			}
			if err := t.fuseRemove(dir, name, fuseRmdir); err != nil {
				return errno(err)
			}
		} else if err := dir.Rmdir(name); err != nil {
			return errno(err)
		}
		t.P.k.removed(dir, name, child)
		return 0
	}
	if child.IsDir() && dir.Child(name) == child {
		return errno(EISDIR)
	}
	if fuseNodeOf(dir) != nil {
		if child.IsDir() {
			return errno(EISDIR)
		}
		if err := t.fuseRemove(dir, name, fuseUnlink); err != nil {
			return errno(err)
		}
	} else if err := dir.Unlink(name); err != nil {
		return errno(err)
	}
	t.P.k.removed(dir, name, child)
	return 0
}

func (t *Thread) sysSymlinkat(target uint64, dirfd int, linkpath uint64) uint64 {
	tg, err := t.str(target)
	if err != nil {
		return errno(err)
	}
	p, err := t.str(linkpath)
	if err != nil {
		return errno(err)
	}
	dir, name, child, err := t.parentAt(dirfd, p)
	if err != nil {
		return errno(err)
	}
	if child != nil || dir.Child(name) != nil {
		return errno(EEXIST)
	}
	if err := t.mayCreate(dir); err != nil {
		return errno(err)
	}
	var n *vfs.Inode
	if fuseNodeOf(dir) != nil {
		n, err = t.fuseSymlink(dir, name, tg)
	} else {
		uid, gid := t.creds()
		n, err = dir.Symlink(name, tg, uid, gid)
	}
	if err != nil {
		return errno(err)
	}
	t.P.k.entryEvent(dir, name, n, IN_CREATE)
	return 0
}

func (t *Thread) sysLinkat(olddirfd int, oldpath uint64, newdirfd int, newpath uint64, flags int) uint64 {
	op, err := t.str(oldpath)
	if err != nil {
		return errno(err)
	}
	np, err := t.str(newpath)
	if err != nil {
		return errno(err)
	}
	src, err := t.lookupAt(olddirfd, op, flags&AT_SYMLINK_FOLLOW != 0, flags)
	if err != nil {
		return errno(err)
	}
	if src.IsDir() {
		return errno(EPERM)
	}
	dir, name, child, err := t.parentAt(newdirfd, np)
	if err != nil {
		return errno(err)
	}
	if child != nil || dir.Child(name) != nil {
		return errno(EEXIST)
	}
	if dir.FS != src.FS {
		return errno(EXDEV)
	}
	if err := t.mayCreate(dir); err != nil {
		return errno(err)
	}
	if fuseNodeOf(dir) != nil {
		if err := t.fuseLink(dir, name, src); err != nil {
			return errno(err)
		}
	} else if err := dir.HardLink(name, src); err != nil {
		return errno(err)
	}
	t.P.k.fileEvent(src, t.at, IN_ATTRIB)
	t.P.k.entryEvent(dir, name, src, IN_CREATE)
	return 0
}

func (t *Thread) sysRenameat2(olddirfd int, oldpath uint64, newdirfd int, newpath uint64, flags int) uint64 {
	const (
		RENAME_NOREPLACE = 1
		RENAME_EXCHANGE  = 2
	)
	op, err := t.str(oldpath)
	if err != nil {
		return errno(err)
	}
	np, err := t.str(newpath)
	if err != nil {
		return errno(err)
	}
	sdir, sname, schild, err := t.parentAt(olddirfd, op)
	if err != nil {
		return errno(err)
	}
	if schild == nil {
		return errno(ENOENT)
	}
	ddir, dname, dchild, err := t.parentAt(newdirfd, np)
	if err != nil {
		return errno(err)
	}
	if sname == "." || sname == ".." || dname == "." || dname == ".." {
		return errno(EBUSY)
	}
	if flags&RENAME_NOREPLACE != 0 && dchild != nil {
		return errno(EEXIST)
	}
	if flags&RENAME_EXCHANGE != 0 && dchild == nil {
		return errno(ENOENT)
	}
	if schild != dchild {
		if err := t.mayRename(sdir, schild, ddir, dchild, flags&RENAME_EXCHANGE != 0); err != nil {
			return errno(err)
		}
	}
	if fuseNodeOf(sdir) != nil {
		if sdir.FS != ddir.FS {
			return errno(EXDEV)
		}
		if schild == dchild && flags&RENAME_EXCHANGE == 0 {
			return 0
		}
		if err := t.fuseRename(sdir, sname, ddir, dname, flags); err != nil {
			return errno(err)
		}
		if flags&RENAME_EXCHANGE != 0 {
			t.P.k.renamed(dirEntry{sdir, sname}, dirEntry{ddir, dname}, schild, nil)
			t.P.k.renamed(dirEntry{ddir, dname}, dirEntry{sdir, sname}, dchild, nil)
		} else {
			t.P.k.renamed(dirEntry{sdir, sname}, dirEntry{ddir, dname}, schild, dchild)
		}
		return 0
	}
	if flags&RENAME_EXCHANGE != 0 {
		a := sdir.Child(sname)
		b := ddir.Child(dname)
		if err := vfs.Exchange(sdir, sname, ddir, dname); err != nil {
			return errno(err)
		}
		t.P.k.renamed(dirEntry{sdir, sname}, dirEntry{ddir, dname}, a, nil)
		t.P.k.renamed(dirEntry{ddir, dname}, dirEntry{sdir, sname}, b, nil)
		return 0
	}
	n, old := sdir.Child(sname), ddir.Child(dname)
	rename := vfs.Rename
	if flags&RENAME_NOREPLACE != 0 {
		rename = vfs.RenameNoReplace
	}
	if err := rename(sdir, sname, ddir, dname); err != nil {
		return errno(err)
	}
	if n != old {
		t.P.k.renamed(dirEntry{sdir, sname}, dirEntry{ddir, dname}, n, old)
	}
	return 0
}

// mayRename checks moving src from sdir to ddir in place of dst, which is nil
// if there is nothing yet, or goes to sdir if exchange is set.
func (t *Thread) mayRename(sdir, src, ddir, dst *vfs.Inode, exchange bool) error {
	if err := t.mayDelete(sdir, src); err != nil {
		return err
	}
	if dst == nil {
		if err := t.mayCreate(ddir); err != nil {
			return err
		}
	} else if err := t.mayDelete(ddir, dst); err != nil {
		return err
	}
	if sdir == ddir {
		return nil
	}
	// The ".." of a directory changes with its parent.
	if src.IsDir() {
		if err := t.access(src, 2); err != nil {
			return err
		}
	}
	if exchange && dst.IsDir() {
		return t.access(dst, 2)
	}
	return nil
}

func (t *Thread) sysReadlinkat(dirfd int, pathname, buf, size uint64) uint64 {
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	n, err := t.lookupAt(dirfd, p, false, AT_EMPTY_PATH)
	if err != nil {
		return errno(err)
	}
	if !n.IsSymlink() {
		return errno(EINVAL)
	}
	if n.Guard != nil {
		if err := n.Guard(t); err != nil {
			return errno(err)
		}
	}
	if int(size) <= 0 {
		return errno(EINVAL)
	}
	var target string
	if fn := fuseNodeOf(n); fn != nil {
		if target, err = fn.c.readlink(t, fn); err != nil {
			return errno(err)
		}
	} else {
		target = t.walker().Readlink(n)
	}
	b := []byte(target)
	if uint64(len(b)) > size {
		b = b[:size]
	}
	if err := t.P.MM.CopyOut(buf, b); err != nil {
		return errno(EFAULT)
	}
	return uint64(len(b))
}

func (t *Thread) sysFaccessat(dirfd int, pathname uint64, mode int, flags int) uint64 {
	if mode&^7 != 0 || flags&^(AT_EACCESS|AT_SYMLINK_NOFOLLOW|AT_EMPTY_PATH) != 0 {
		return errno(EINVAL)
	}
	p, err := t.str(pathname)
	if err != nil {
		return errno(err)
	}
	c := t.P.creds()
	if flags&AT_EACCESS == 0 {
		// A set-user-ID program asks for the user who started it.
		c.FSUID, c.FSGID = c.UID, c.GID
		if c.secure&secNoFixup == 0 {
			c.effective = 0
			if c.UID == 0 {
				c.effective = c.permitted
			}
		}
	}
	t.as = &c
	defer func() { t.as = nil }()
	n, err := t.lookupAt(dirfd, p, flags&AT_SYMLINK_NOFOLLOW == 0, flags)
	if err != nil {
		return errno(err)
	}
	if fn := fuseNodeOf(n); fn != nil && !fn.c.defaultPerms {
		return t.fuseAccess(n, mode)
	}
	if mode == 0 {
		return 0
	}
	if mode&2 != 0 && n.ReadOnly() && (n.IsReg() || n.IsDir()) {
		return errno(EROFS)
	}
	return errno(t.access(n, uint32(mode&7)))
}

// changeMeta changes the mode or owner of n.
func (t *Thread) changeMeta(n *vfs.Inode, change func()) {
	if err := n.ChangeMeta(change); err != nil {
		t.P.k.Unsupported("storing the mode and owner of files in this bind mount")
	}
}

func (t *Thread) chmod(n *vfs.Inode, mode uint32) uint64 {
	if n.ReadOnly() { // as Linux: mnt_want_write comes before the permission
		return errno(EROFS)
	}
	if fuseNodeOf(n) != nil {
		return t.fuseChmod(n, mode)
	}
	if !t.P.Creds.owns(n) {
		return errno(EPERM)
	}
	if !t.P.Creds.inGroup(n.GID) && !t.capable(capFSetID) {
		mode &^= S_ISGID
	}
	t.changeMeta(n, func() {
		n.Mode = n.Mode&S_IFMT | mode&0o7777
		n.Ctime = time.Now()
	})
	t.P.k.fileEvent(n, t.at, IN_ATTRIB)
	return 0
}

func (t *Thread) chown(n *vfs.Inode, uid, gid uint32) uint64 {
	if n.ReadOnly() {
		return errno(EROFS)
	}
	if fuseNodeOf(n) != nil {
		return t.fuseChown(n, uid, gid)
	}
	if !t.P.Creds.mayChown(n, uid, gid) {
		return errno(EPERM)
	}
	t.changeMeta(n, func() {
		if uid != 0xFFFFFFFF {
			n.UID = uid
		}
		if gid != 0xFFFFFFFF {
			n.GID = gid
		}
		if !n.IsDir() {
			dropPrivs(n)
		}
		n.Ctime = time.Now()
	})
	t.P.k.fileEvent(n, t.at, IN_ATTRIB)
	return 0
}

func (t *Thread) fileInode(fd int) (*vfs.Inode, error) {
	t.at = dirEntry{}
	f, err := t.getIOFile(fd)
	if err != nil {
		return nil, err
	}
	defer f.DecRef()
	if f.Inode == nil {
		return nil, EINVAL
	}
	t.at = f.at
	return f.Inode, nil
}

func (t *Thread) sysUtimensat(dirfd int, pathname, times uint64, flags int) uint64 {
	var n *vfs.Inode
	var err error
	if pathname == 0 {
		n, err = t.fileInode(dirfd)
	} else {
		var p string
		p, err = t.str(pathname)
		if err != nil {
			return errno(err)
		}
		n, err = t.lookupAt(dirfd, p, flags&AT_SYMLINK_NOFOLLOW == 0, flags)
	}
	if err != nil {
		return errno(err)
	}
	now := time.Now()
	at, mt := now, now
	isNow := true
	// What FUSE is told: which times change, and which to now.
	fa := fuseSetattrArgs{valid: fattrAtime | fattrMtime | fattrAtimeNow | fattrMtimeNow}
	if times != 0 {
		var b [32]byte
		if err := t.P.MM.CopyIn(times, b[:]); err != nil {
			return errno(EFAULT)
		}
		le := binary.LittleEndian
		const UTIME_NOW, UTIME_OMIT = 1<<30 - 1, 1<<30 - 2
		an, mn := le.Uint64(b[8:]), le.Uint64(b[24:])
		if an == UTIME_OMIT && mn == UTIME_OMIT {
			return 0
		}
		isNow = an == UTIME_NOW && mn == UTIME_NOW
		conv := func(off int, cur time.Time) time.Time {
			sec, nsec := int64(le.Uint64(b[off:])), int64(le.Uint64(b[off+8:]))
			bits := uint32(fattrAtime | fattrAtimeNow)
			if off != 0 {
				bits = fattrMtime | fattrMtimeNow
			}
			switch nsec {
			case UTIME_NOW:
				return now
			case UTIME_OMIT:
				fa.valid &^= bits
				return cur
			}
			fa.valid &^= bits & (fattrAtimeNow | fattrMtimeNow)
			return time.Unix(sec, nsec)
		}
		at = conv(0, n.Atime)
		mt = conv(16, n.Mtime)
	}
	if fuseNodeOf(n) != nil {
		if check, err := t.fuseChecks(n); err != nil {
			return errno(err)
		} else if check {
			if err := t.mayTouch(n, isNow); err != nil {
				return errno(err)
			}
		}
		fa.atime, fa.mtime = at, mt
		return t.fuseSetattr(n, fa)
	}
	if err := t.mayTouch(n, isNow); err != nil {
		return errno(err)
	}
	n.SetTimes(at, mt)
	t.P.k.fileEvent(n, t.at, IN_ATTRIB)
	return 0
}

func (t *Thread) truncate(n *vfs.Inode, size int64) uint64 {
	if n.IsDir() {
		return errno(EISDIR)
	}
	if !n.IsReg() {
		return errno(EINVAL)
	}
	if size < 0 {
		return errno(EINVAL)
	}
	if fuseNodeOf(n) != nil {
		return t.fuseTruncate(n, size, nil)
	}
	if err := sealsAllowSize(n, size); err != nil {
		return errno(err)
	}
	w, err := n.Writable()
	if err != nil {
		return errno(err)
	}
	if err := w.Truncate(size); err != nil {
		return errno(err)
	}
	t.P.k.fileTruncated(n, size)
	t.written(n)
	n.Mtime = time.Now()
	n.Ctime = n.Mtime
	t.P.k.fileEvent(n, t.at, IN_MODIFY)
	return 0
}

func (t *Thread) sysDup3(oldfd, newfd int, flags int) uint64 {
	if flags&^O_CLOEXEC != 0 || oldfd == newfd {
		return errno(EINVAL)
	}
	f, err := t.getFile(oldfd)
	if err != nil {
		return errno(err)
	}
	if newfd < 0 || newfd >= t.P.fdLimit() {
		f.DecRef()
		return errno(EBADF)
	}
	t.FDs().InstallAt(newfd, f, flags&O_CLOEXEC != 0)
	return uint64(newfd)
}

const (
	F_DUPFD         = 0
	F_GETFD         = 1
	F_SETFD         = 2
	F_GETFL         = 3
	F_SETFL         = 4
	F_GETLK         = 5
	F_SETLK         = 6
	F_SETLKW        = 7
	F_SETOWN        = 8
	F_GETOWN        = 9
	F_SETSIG        = 10
	F_GETSIG        = 11
	F_OFD_GETLK     = 36
	F_OFD_SETLK     = 37
	F_OFD_SETLKW    = 38
	F_CREATED_QUERY = 1028
	F_DUPFD_CLOEXEC = 1030
	F_SETPIPE_SZ    = 1031
	F_GETPIPE_SZ    = 1032
	F_ADD_SEALS     = 1033
	F_GET_SEALS     = 1034
	FD_CLOEXEC      = 1
)

func (t *Thread) sysFcntl(fd int, cmd int, arg uint64) uint64 {
	p := t.P
	switch cmd {
	case F_DUPFD, F_DUPFD_CLOEXEC:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		nfd, err := t.FDs().Install(f, int(arg), cmd == F_DUPFD_CLOEXEC, p.fdLimit())
		if err != nil {
			return errno(err)
		}
		return uint64(nfd)
	case F_GETFD:
		c, err := t.FDs().CloExec(fd)
		if err != nil {
			return errno(err)
		}
		if c {
			return FD_CLOEXEC
		}
		return 0
	case F_SETFD:
		return errno(t.FDs().SetCloExec(fd, arg&FD_CLOEXEC != 0))
	case F_GETFL:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		return uint64(f.Flags())
	case F_SETFL:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		const settable = O_APPEND | O_NONBLOCK | O_DIRECT | O_NOATIME | O_ASYNC
		f.SetFlags(f.Flags()&^settable | int(arg)&settable)
		f.setAsync(p.k, fd, int(arg)&O_ASYNC != 0)
		if s, ok := f.Ops.(interface{ SetNonblock(bool) }); ok {
			s.SetNonblock(int(arg)&O_NONBLOCK != 0)
		}
		return 0
	case F_GETLK, F_SETLK, F_SETLKW, F_OFD_GETLK, F_OFD_SETLK, F_OFD_SETLKW:
		return t.sysFcntlLock(fd, cmd, arg)
	case F_SETOWN, F_GETOWN, F_SETOWN_EX, F_GETOWN_EX, F_SETSIG, F_GETSIG:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		return t.fcntlOwner(f, cmd, arg)
	case F_SETLEASE, F_GETLEASE:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		return t.fcntlLease(f, fd, cmd, arg)
	case F_CREATED_QUERY:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		if f.created {
			return 1
		}
		return 0
	case F_GETPIPE_SZ:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		e := pipeOf(f)
		if e == nil {
			return errno(EBADF)
		}
		e.p.mu.Lock()
		defer e.p.mu.Unlock()
		return uint64(e.p.size())
	case F_SETPIPE_SZ:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		e := pipeOf(f)
		if e == nil {
			return errno(EBADF)
		}
		return e.p.resize(t, int(uint32(arg)))
	case F_ADD_SEALS, F_GET_SEALS:
		f, err := t.getFile(fd)
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		if f.Inode == nil || !f.Inode.Sealable {
			return errno(EINVAL)
		}
		if cmd == F_GET_SEALS {
			return uint64(f.Inode.Seals.Load())
		}
		return errno(addSeals(f, uint32(arg)))
	}
	p.k.Unsupported("fcntl " + itoa(cmd))
	return errno(EINVAL)
}

func (t *Thread) sysIoctl(fd int, cmd, arg uint64) uint64 {
	cmd = uint64(uint32(cmd)) // musl passes a sign-extended int
	f, err := t.getIOFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	const (
		FIONBIO  = 0x5421
		FIOCLEX  = 0x5451
		FIONCLEX = 0x5450
		FIOASYNC = 0x5452
	)
	switch cmd {
	case FIONBIO:
		var b [4]byte
		if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
			return errno(EFAULT)
		}
		if binary.LittleEndian.Uint32(b[:]) != 0 {
			f.SetFlags(f.Flags() | O_NONBLOCK)
		} else {
			f.SetFlags(f.Flags() &^ O_NONBLOCK)
		}
		return 0
	case FIOCLEX:
		return errno(t.FDs().SetCloExec(fd, true))
	case FIONCLEX:
		return errno(t.FDs().SetCloExec(fd, false))
	case FIOASYNC:
		var b [4]byte
		if err := t.P.MM.CopyIn(arg, b[:]); err != nil {
			return errno(EFAULT)
		}
		on := binary.LittleEndian.Uint32(b[:]) != 0
		if on {
			f.SetFlags(f.Flags() | O_ASYNC)
		} else {
			f.SetFlags(f.Flags() &^ O_ASYNC)
		}
		f.setAsync(t.P.k, fd, on)
		return 0
	}
	r, err := f.Ops.Ioctl(t, f, cmd, arg)
	if err == ENOTTY {
		if r, ok := t.fsAttrIoctl(f.Inode, cmd, arg); ok {
			return r
		}
	}
	if err != nil {
		if err == ENOTTY && cmd != 0x5401 && cmd != 0x5413 {
			t.P.k.Unsupported("ioctl " + itoa(int(cmd)))
		}
		return errno(err)
	}
	return r
}

func (t *Thread) sysPipe2(fds uint64, flags int) uint64 {
	if flags&^(O_CLOEXEC|O_NONBLOCK|O_DIRECT) != 0 {
		return errno(EINVAL)
	}
	r, w := newPipeFiles()
	if max := t.P.k.pipeMaxSize(); max < pipeBuf && !t.capable(capSysResource) {
		// pipe-max-size caps a new pipe too, for those who may not go
		// above it (Linux 4.9).
		r.Ops.(*pipeEnd).p.limit = max
	}
	if flags&O_NONBLOCK != 0 {
		r.SetFlags(r.Flags() | O_NONBLOCK)
		w.SetFlags(w.Flags() | O_NONBLOCK)
	}
	cloexec := flags&O_CLOEXEC != 0
	rfd, err := t.FDs().Install(r, 0, cloexec, t.P.fdLimit())
	if err != nil {
		w.DecRef()
		return errno(err)
	}
	wfd, err := t.FDs().Install(w, 0, cloexec, t.P.fdLimit())
	if err != nil {
		t.FDs().Close(rfd)
		return errno(err)
	}
	var b [8]byte
	binary.LittleEndian.PutUint32(b[0:], uint32(rfd))
	binary.LittleEndian.PutUint32(b[4:], uint32(wfd))
	if err := t.P.MM.CopyOut(fds, b[:]); err != nil {
		t.FDs().Close(rfd)
		t.FDs().Close(wfd)
		return errno(EFAULT)
	}
	return 0
}

// sysSendfile copies between files through the kernel.
func (t *Thread) sysSendfile(outfd, infd int, offp, count uint64) uint64 {
	in, err := t.getFile(infd)
	if err != nil {
		return errno(err)
	}
	defer in.DecRef()
	if in.Inode == nil || !in.Inode.IsReg() {
		return errno(EINVAL) // callers then fall back to read
	}
	out, err := t.getFile(outfd)
	if err != nil {
		return errno(err)
	}
	defer out.DecRef()
	var off int64
	usingOff := offp != 0
	if usingOff {
		var b [8]byte
		if err := t.P.MM.CopyIn(offp, b[:]); err != nil {
			return errno(EFAULT)
		}
		off = int64(binary.LittleEndian.Uint64(b[:]))
	}
	buf := make([]byte, min(count, 1<<20))
	regular := in.Inode != nil && in.Inode.IsReg()
	var total uint64
	for total < count {
		chunk := buf[:min(uint64(len(buf)), count-total)]
		var n int
		if usingOff {
			n, err = in.Ops.Pread(t, in, chunk, off)
			off += int64(n)
		} else {
			n, err = in.Ops.Read(t, in, chunk)
		}
		if n == 0 || err != nil {
			break
		}
		w, werr := out.Ops.Write(t, out, chunk[:n])
		total += uint64(w)
		if werr != nil {
			if total == 0 {
				return errno(werr)
			}
			break
		}
		if !regular {
			// A pipe, socket or terminal: return what arrived instead of
			// blocking for more (which would also swallow an EOF).
			break
		}
	}
	if usingOff {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], uint64(off))
		t.P.MM.CopyOut(offp, b[:])
	}
	if err != nil && total == 0 {
		return errno(err)
	}
	return total
}

// sysFsync implements fsync and fdatasync.
func (t *Thread) sysFsync(fd int) error {
	f, err := t.getFile(fd)
	if err != nil {
		return err
	}
	defer f.DecRef()
	if f.Flags()&O_PATH != 0 {
		return EBADF
	}
	if f.Inode == nil || !f.Inode.IsReg() && !f.Inode.IsDir() {
		return EINVAL
	}
	if ok, err := t.fuseFsync(f); ok {
		return err
	}
	defer t.cpu.enter(t.cpu.enter(cpuFile))
	if o := t.P.k.sharedObject(f.Inode); o != nil {
		o.WriteBack()
	}
	return f.Inode.Sync()
}

// sync_file_range flags.
const (
	syncFileRangeWaitBefore = 1
	syncFileRangeWrite      = 2
	syncFileRangeWaitAfter  = 4
)

// sysSyncFileRange implements sync_file_range. Starting the writeback
// (SYNC_FILE_RANGE_WRITE alone, which PostgreSQL sends as a hint after its
// writes) is passed to the host file where the host has such a call (Linux),
// and does nothing elsewhere: the host writes back on its own. Only waiting
// for it to finish (SYNC_FILE_RANGE_WAIT_AFTER) syncs the file.
func (t *Thread) sysSyncFileRange(fd int, off, n int64, flags uint32) error {
	f, err := t.getFile(fd)
	if err != nil {
		return err
	}
	defer f.DecRef()
	if f.Flags()&O_PATH != 0 {
		return EBADF
	}
	if flags&^(syncFileRangeWaitBefore|syncFileRangeWrite|syncFileRangeWaitAfter) != 0 || off < 0 || off+n < 0 || off+n < off {
		return EINVAL
	}
	if f.Inode == nil || !f.Inode.IsReg() && !f.Inode.IsDir() && !f.Inode.IsSymlink() {
		return ESPIPE
	}
	if flags&syncFileRangeWaitAfter == 0 {
		if flags&syncFileRangeWrite != 0 {
			f.Inode.StartWriteback(off, n)
		}
		return nil
	}
	return t.sysFsync(fd)
}

// syncAll writes all host files to disk (sync, syncfs).
func (k *Kernel) syncAll() error {
	k.sharedMu.Lock()
	objs := make([]*mm.SharedObject, 0, len(k.sharedObjs))
	for _, o := range k.sharedObjs {
		objs = append(objs, o)
	}
	k.sharedMu.Unlock()
	for _, o := range objs {
		o.WriteBack()
	}
	return k.Root.SyncAll()
}

func (t *Thread) sysStatfs(n *vfs.Inode, err error, buf uint64) uint64 {
	if err != nil {
		return errno(err)
	}
	if fuseNodeOf(n) != nil {
		return t.fuseStatfs(n, buf)
	}
	b := make([]byte, 120)
	le := binary.LittleEndian
	le.PutUint64(b[0:], 0x794c7630) // overlayfs magic
	if n != nil && n.FS == t.P.k.ptys.dir.FS {
		le.PutUint64(b[0:], ptsMag) // older C libraries check for devpts
	}
	if s := t.P.k.selinux; s != nil && n != nil && n.FS == s.fs {
		le.PutUint64(b[0:], selinuxMagic) // how libselinux finds it
	}
	if n != nil && t.P.k.bpfs != nil && t.P.k.bpf().isBpfFS(n.FS) {
		le.PutUint64(b[0:], bpfFsMagic)
	}
	le.PutUint64(b[8:], 4096)
	le.PutUint64(b[16:], 1<<26)
	le.PutUint64(b[24:], 1<<25)
	le.PutUint64(b[32:], 1<<25)
	if blocks, ok := t.P.k.shmBlocks(n); ok {
		le.PutUint64(b[0:], tmpfsMagic)
		for _, at := range []int{16, 24, 32} {
			le.PutUint64(b[at:], blocks)
		}
	}
	if n != nil && n.FS != nil && n.FS.Limit > 0 { // a tmpfs with a size, /dev/shm too
		blocks, used := uint64(n.FS.Limit)/4096, uint64(n.FS.Usage()+4095)/4096
		free := blocks - min(used, blocks)
		le.PutUint64(b[0:], tmpfsMagic)
		le.PutUint64(b[16:], blocks)
		le.PutUint64(b[24:], free)
		le.PutUint64(b[32:], free)
	}
	le.PutUint64(b[40:], 1<<20)
	le.PutUint64(b[48:], 1<<19)
	le.PutUint64(b[64:], 255)
	le.PutUint64(b[72:], 4096)
	return errno(t.P.MM.CopyOut(buf, b))
}

func (t *Thread) sysXattr(nr uint64, a0, a1, a2, a3, a4 uint64) uint64 {
	// The f calls take a descriptor, the l calls do not follow a link.
	var n *vfs.Inode
	var err error
	var at string // the path, for a label from file_contexts
	switch nr {
	case SYS_FGETXATTR, SYS_FSETXATTR, SYS_FREMOVEXATTR, SYS_FLISTXATTR:
		n, err = t.fileInode(int(int32(a0)))
		if f, e := t.getFile(int(int32(a0))); e == nil {
			at = f.Path
			f.DecRef()
		}
	default:
		var p string
		if p, err = t.str(a0); err == nil {
			at = t.absPath(AT_FDCWD, p)
			follow := nr == SYS_GETXATTR || nr == SYS_SETXATTR || nr == SYS_REMOVEXATTR || nr == SYS_LISTXATTR
			n, err = t.lookupAt(AT_FDCWD, p, follow, 0)
		}
	}
	if err != nil {
		return errno(err)
	}
	if fuseNodeOf(n) != nil {
		var name string
		switch nr {
		case SYS_LISTXATTR, SYS_LLISTXATTR, SYS_FLISTXATTR:
		default:
			if name, err = t.str(a1); err != nil {
				return errno(err)
			}
		}
		if r, ok := t.fuseXattr(nr, n, name, a1, a2, a3, a4); ok {
			return r
		}
	}
	switch nr {
	case SYS_GETXATTR, SYS_LGETXATTR, SYS_FGETXATTR:
		name, err := t.str(a1)
		if err != nil {
			return errno(err)
		}
		if err := t.mayXattr(n, name, false); err != nil {
			return errno(err)
		}
		v, ok := n.Xattr[name]
		if s := t.P.k.selinux; !ok && name == "security.selinux" && s != nil {
			// Under SELinux every file has a label, if only unlabeled.
			// Android's restorecon fails on ENODATA. The image's labels
			// are not kept (the layers have no xattrs): restorecon's.
			v, ok = []byte(s.fileLabel(at, n)+"\x00"), true
		}
		if !ok {
			return errno(ENODATA)
		}
		if a3 == 0 {
			return uint64(len(v))
		}
		if uint64(len(v)) > a3 {
			return errno(ERANGE)
		}
		return errno2(uint64(len(v)), t.P.MM.CopyOut(a2, v))
	case SYS_SETXATTR, SYS_LSETXATTR, SYS_FSETXATTR:
		name, err := t.str(a1)
		if err != nil {
			return errno(err)
		}
		if a3 > 65536 {
			return errno(E2BIG)
		}
		if err := t.mayXattr(n, name, true); err != nil {
			return errno(err)
		}
		v := make([]byte, a3)
		if err := t.P.MM.CopyIn(a2, v); err != nil {
			return errno(EFAULT)
		}
		if _, ok := parseFileCaps(v); !ok && name == xattrCapability {
			return errno(EINVAL)
		}
		if n.Xattr == nil {
			n.Xattr = map[string][]byte{}
		}
		n.Xattr[name] = v
		t.P.k.fileEvent(n, t.at, IN_ATTRIB)
		return 0
	case SYS_REMOVEXATTR, SYS_LREMOVEXATTR, SYS_FREMOVEXATTR:
		name, err := t.str(a1)
		if err != nil {
			return errno(err)
		}
		if err := t.mayXattr(n, name, true); err != nil {
			return errno(err)
		}
		if _, ok := n.Xattr[name]; !ok {
			return errno(ENODATA)
		}
		delete(n.Xattr, name)
		t.P.k.fileEvent(n, t.at, IN_ATTRIB)
		return 0
	case SYS_LISTXATTR, SYS_LLISTXATTR, SYS_FLISTXATTR:
		var out []byte
		for k := range n.Xattr {
			if strings.HasPrefix(k, "trusted.") && !t.capable(capSysAdmin) {
				continue
			}
			out = append(out, k...)
			out = append(out, 0)
		}
		if a2 == 0 {
			return uint64(len(out))
		}
		if uint64(len(out)) > a2 {
			return errno(ERANGE)
		}
		return errno2(uint64(len(out)), t.P.MM.CopyOut(a1, out))
	}
	return errno(EOPNOTSUPP)
}

// mayXattr checks access to the extended attribute name of n (xattr(7)).
func (t *Thread) mayXattr(n *vfs.Inode, name string, write bool) error {
	if write && n.ReadOnly() {
		return EROFS
	}
	switch ns, _, _ := strings.Cut(name, "."); {
	case name == xattrCapability:
		if write && !t.capable(capSetFCap) {
			return EPERM
		}
	case name == "security.selinux" && t.P.k.Android:
		// Labels are SELinux's to allow (permissive here), as relabeling.
		if write && !t.P.Creds.owns(n) && !t.capable(capFOwner) {
			return EPERM
		}
	case ns == "security":
		if write && !t.capable(capSysAdmin) {
			return EPERM
		}
	case ns == "trusted":
		if !t.capable(capSysAdmin) {
			if write {
				return EPERM
			}
			return ENODATA
		}
	case ns == "user":
		if !n.IsReg() && !n.IsDir() {
			if write {
				return EPERM
			}
			return ENODATA
		}
		if !write {
			return t.access(n, 4)
		}
		if n.IsDir() && n.Mode&0o1000 != 0 && !t.P.Creds.owns(n) {
			return EPERM
		}
		return t.access(n, 2)
	default: // system.posix_acl_*
		if write && !t.P.Creds.owns(n) {
			return EPERM
		}
	}
	return nil
}

func errno2(ok uint64, err error) uint64 {
	if err != nil {
		return errno(EFAULT)
	}
	return ok
}

func (t *Thread) fsSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	case SYS_OPENAT:
		return t.sysOpenat(i(a0), a1, i(a2), uint32(a3)), true
	case SYS_OPENAT2:
		var b [24]byte
		if err := t.P.MM.CopyIn(a2, b[:]); err != nil {
			return errno(EFAULT), true
		}
		if a3 < 24 {
			return errno(EINVAL), true
		}
		if binary.LittleEndian.Uint64(b[16:]) != 0 {
			// RESOLVE_*: rules that are not enforced must not look as if
			// they were. Programs do without on older kernels.
			return errno(ENOSYS), true
		}
		return t.sysOpenat(i(a0), a1, int(binary.LittleEndian.Uint64(b[0:])), uint32(binary.LittleEndian.Uint64(b[8:]))), true
	case SYS_CLOSE:
		return t.sysClose(i(a0)), true
	case SYS_CLOSE_RANGE:
		const CLOSE_RANGE_UNSHARE, CLOSE_RANGE_CLOEXEC = 2, 4
		if a2&^(CLOSE_RANGE_UNSHARE|CLOSE_RANGE_CLOEXEC) != 0 || uint32(a0) > uint32(a1) {
			return errno(EINVAL), true
		}
		if a2&CLOSE_RANGE_UNSHARE != 0 {
			t.unshareFiles() // the range goes from a table of its own
		}
		lo, hi := uint64(uint32(a0)), uint64(uint32(a1))
		if hi > 1<<20 {
			hi = 1 << 20
		}
		if lo <= hi {
			t.FDs().CloseRange(int(lo), int(hi), a2&CLOSE_RANGE_CLOEXEC != 0)
		}
		return 0, true
	case SYS_READ:
		return t.sysRead(i(a0), a1, a2), true
	case SYS_WRITE:
		return t.sysWrite(i(a0), a1, a2), true
	case SYS_READV:
		return t.sysReadv(i(a0), a1, i(a2), 0, false), true
	case SYS_WRITEV:
		return t.sysWritev(i(a0), a1, i(a2), 0, false), true
	case SYS_PREAD64:
		return t.sysPread(i(a0), a1, a2, int64(a3)), true
	case SYS_PWRITE64:
		return t.sysPwrite(i(a0), a1, a2, int64(a3)), true
	case SYS_PREADV2:
		if a5&^0x1f != 0 { // RWF_*; those for reading change nothing here
			return errno(EOPNOTSUPP), true
		}
		if int64(a3) == -1 {
			return t.sysReadv(i(a0), a1, i(a2), 0, false), true
		}
		return t.sysReadv(i(a0), a1, i(a2), int64(a3), true), true
	case SYS_PWRITEV2:
		return t.sysPwritev2(i(a0), a1, i(a2), int64(a3), a5), true
	case SYS_PREADV:
		if int64(a3) == -1 {
			return t.sysReadv(i(a0), a1, i(a2), 0, false), true
		}
		return t.sysReadv(i(a0), a1, i(a2), int64(a3), true), true
	case SYS_PWRITEV:
		if int64(a3) == -1 {
			return t.sysWritev(i(a0), a1, i(a2), 0, false), true
		}
		return t.sysWritev(i(a0), a1, i(a2), int64(a3), true), true
	case SYS_LSEEK:
		return t.sysLseek(i(a0), int64(a1), i(a2)), true
	case SYS_FSTAT:
		return t.sysFstat(i(a0), a1), true
	case SYS_NEWFSTATAT:
		return t.sysNewfstatat(i(a0), a1, a2, i(a3)), true
	case SYS_STATX:
		return t.sysStatx(i(a0), a1, i(a2), uint32(a3), a4), true
	case SYS_GETDENTS64:
		return t.sysGetdents64(i(a0), a1, a2), true
	case SYS_GETCWD:
		return t.sysGetcwd(a0, a1), true
	case SYS_CHDIR:
		return t.sysChdir(a0), true
	case SYS_FCHDIR:
		return t.sysFchdir(i(a0)), true
	case SYS_CHROOT:
		return t.sysChroot(a0), true
	case SYS_MKDIRAT:
		return t.sysMkdirat(i(a0), a1, uint32(a2)), true
	case SYS_MKNODAT:
		return t.sysMknodat(i(a0), a1, uint32(a2), a3), true
	case SYS_UNLINKAT:
		return t.sysUnlinkat(i(a0), a1, i(a2)), true
	case SYS_SYMLINKAT:
		return t.sysSymlinkat(a0, i(a1), a2), true
	case SYS_LINKAT:
		return t.sysLinkat(i(a0), a1, i(a2), a3, i(a4)), true
	case SYS_RENAMEAT:
		return t.sysRenameat2(i(a0), a1, i(a2), a3, 0), true
	case SYS_RENAMEAT2:
		return t.sysRenameat2(i(a0), a1, i(a2), a3, i(a4)), true
	case SYS_READLINKAT:
		return t.sysReadlinkat(i(a0), a1, a2, a3), true
	case SYS_FACCESSAT:
		return t.sysFaccessat(i(a0), a1, i(a2), 0), true
	case SYS_FACCESSAT2:
		return t.sysFaccessat(i(a0), a1, i(a2), i(a3)), true
	case SYS_FCHMOD:
		n, err := t.fileInode(i(a0))
		if err != nil {
			return errno(err), true
		}
		return t.chmod(n, uint32(a1)), true
	case SYS_FCHMODAT:
		p, err := t.str(a1)
		if err != nil {
			return errno(err), true
		}
		n, err := t.lookupAt(i(a0), p, true, 0)
		if err != nil {
			return errno(err), true
		}
		return t.chmod(n, uint32(a2)), true
	case SYS_FCHMODAT2:
		if a3&^(AT_SYMLINK_NOFOLLOW|AT_EMPTY_PATH) != 0 {
			return errno(EINVAL), true
		}
		p, err := t.str(a1)
		if err != nil {
			return errno(err), true
		}
		n, err := t.lookupAt(i(a0), p, a3&AT_SYMLINK_NOFOLLOW == 0, i(a3))
		if err != nil {
			return errno(err), true
		}
		if n.Mode&S_IFMT == S_IFLNK {
			return errno(EOPNOTSUPP), true
		}
		return t.chmod(n, uint32(a2)), true
	case SYS_FCHOWN:
		n, err := t.fileInode(i(a0))
		if err == EINVAL {
			if _, f, e := t.sockFile(i(a0)); e == nil {
				// A socket's owner, which Linux's sockfs keeps (Android
				// counts traffic by it); bionic's getaddrinfo looks for
				// the networks it may reach so.
				f.DecRef()
				if uid := uint32(a1); uid != ^uint32(0) && uid != t.P.Creds.EUID && !t.capable(capChown) {
					return errno(EPERM), true
				}
				return 0, true
			}
		}
		if err != nil {
			return errno(err), true
		}
		return t.chown(n, uint32(a1), uint32(a2)), true
	case SYS_FCHOWNAT:
		p, err := t.str(a1)
		if err != nil {
			return errno(err), true
		}
		n, err := t.lookupAt(i(a0), p, i(a4)&AT_SYMLINK_NOFOLLOW == 0, i(a4))
		if err != nil {
			return errno(err), true
		}
		return t.chown(n, uint32(a2), uint32(a3)), true
	case SYS_UTIMENSAT:
		return t.sysUtimensat(i(a0), a1, a2, i(a3)), true
	case SYS_TRUNCATE:
		p, err := t.str(a0)
		if err != nil {
			return errno(err), true
		}
		n, err := t.lookupAt(AT_FDCWD, p, true, 0)
		if err != nil {
			return errno(err), true
		}
		if n.IsReg() {
			if err := t.access(n, 2); err != nil {
				return errno(err), true
			}
			// As vfs_truncate: write access (ETXTBSY for a program that
			// runs), held while the leases break.
			if err := n.GetWrite(); err != nil {
				return errno(err), true
			}
			defer n.PutWrite()
			if err := t.breakLeases(n, true, false); err != nil {
				return errno(err), true
			}
		}
		return t.truncate(n, int64(a1)), true
	case SYS_FTRUNCATE:
		f, err := t.getIOFile(i(a0))
		if err != nil {
			return errno(err), true
		}
		defer f.DecRef()
		if f.Inode == nil || !f.Writable() {
			return errno(EINVAL), true
		}
		t.at = f.at
		if ff, ok := f.Ops.(*fuseFile); ok {
			return t.fuseTruncate(f.Inode, int64(a1), ff.h), true
		}
		return t.truncate(f.Inode, int64(a1)), true
	case SYS_FALLOCATE:
		return t.sysFallocate(i(a0), i(a1), int64(a2), int64(a3)), true
	case SYS_FSYNC, SYS_FDATASYNC:
		return errno(t.sysFsync(i(a0))), true
	case SYS_SYNC:
		t.P.k.syncAll()
		return 0, true
	case SYS_SYNCFS:
		f, err := t.getFile(i(a0))
		if err != nil {
			return errno(err), true
		}
		f.DecRef()
		return errno(t.P.k.syncAll()), true
	case SYS_DUP:
		f, err := t.getFile(i(a0))
		if err != nil {
			return errno(err), true
		}
		return t.newFD(f, false), true
	case SYS_DUP3:
		return t.sysDup3(i(a0), i(a1), i(a2)), true
	case SYS_FCNTL:
		return t.sysFcntl(i(a0), i(a1), a2), true
	case SYS_IOCTL:
		return t.sysIoctl(i(a0), a1, a2), true
	case SYS_PIPE2:
		return t.sysPipe2(a0, i(a1)), true
	case SYS_SENDFILE:
		return t.sysSendfile(i(a0), i(a1), a2, a3), true
	case SYS_COPY_FILE_RANGE:
		return t.sysCopyFileRange(i(a0), a1, i(a2), a3, a4), true
	case SYS_STATFS:
		p, err := t.str(a0)
		if err != nil {
			return errno(err), true
		}
		n, err := t.lookupAt(AT_FDCWD, p, true, 0)
		return t.sysStatfs(n, err, a1), true
	case SYS_FSTATFS:
		f, err := t.getFile(i(a0))
		if err != nil {
			return errno(err), true
		}
		defer f.DecRef()
		return t.sysStatfs(f.Inode, nil, a1), true
	case SYS_FLOCK:
		return t.sysFlock(i(a0), i(a1)), true
	case SYS_MOUNT:
		return t.sysMount(a0, a1, a2, a3, a4), true
	case SYS_UMOUNT2:
		return t.sysUmount(a0), true
	case SYS_GETXATTR, SYS_LGETXATTR, SYS_FGETXATTR, SYS_SETXATTR, SYS_LSETXATTR, SYS_FSETXATTR,
		SYS_LISTXATTR, SYS_LLISTXATTR, SYS_FLISTXATTR, SYS_REMOVEXATTR, SYS_LREMOVEXATTR, SYS_FREMOVEXATTR:
		return t.sysXattr(nr, a0, a1, a2, a3, a4), true
	case SYS_PPOLL:
		return t.sysPpoll(a0, a1, a2, a3), true
	case SYS_PSELECT6:
		return t.sysPselect(i(a0), a1, a2, a3, a4, a5), true
	case SYS_EPOLL_CREATE1:
		return t.sysEpollCreate(i(a0)), true
	case SYS_EPOLL_CTL:
		return t.sysEpollCtl(i(a0), i(a1), i(a2), a3), true
	case SYS_EPOLL_PWAIT:
		return t.sysEpollWait(i(a0), a1, i(a2), i(a3), a4, -2), true
	case SYS_EPOLL_PWAIT2:
		d, err := t.readTimeout(a3)
		if err != nil {
			return errno(err), true
		}
		return t.sysEpollWait(i(a0), a1, i(a2), -1, a4, d), true
	case SYS_EVENTFD2:
		return t.sysEventfd(uint32(a0), i(a1)), true
	case SYS_TIMERFD_CREATE:
		return t.sysTimerfdCreate(i(a0), i(a1)), true
	case SYS_TIMERFD_SETTIME:
		return t.sysTimerfdSettime(i(a0), i(a1), a2, a3), true
	case SYS_TIMERFD_GETTIME:
		return t.sysTimerfdGettime(i(a0), a1), true
	case SYS_SIGNALFD4:
		return t.sysSignalfd(i(a0), a1, a2, i(a3)), true
	case SYS_MEMFD_CREATE:
		const MFD_CLOEXEC, MFD_ALLOW_SEALING, MFD_HUGETLB, MFD_NOEXEC_SEAL, MFD_EXEC = 1, 2, 4, 8, 0x10
		flags := uint32(a1)
		if flags&^(MFD_CLOEXEC|MFD_ALLOW_SEALING|MFD_HUGETLB|MFD_NOEXEC_SEAL|MFD_EXEC|0x3f<<26) != 0 ||
			flags&MFD_NOEXEC_SEAL != 0 && flags&MFD_EXEC != 0 {
			return errno(EINVAL), true
		}
		name, err := t.str(a0)
		if err != nil {
			return errno(err), true
		}
		mode := uint32(0o777)
		if flags&MFD_NOEXEC_SEAL != 0 {
			mode = 0o666
		}
		n := vfs.NewInode(nil, S_IFREG|mode)
		n.Data = &vfs.MemData{}
		n.Sealable = true
		switch {
		case flags&MFD_NOEXEC_SEAL != 0: // implies MFD_ALLOW_SEALING
			n.Seals.Store(F_SEAL_EXEC)
		case flags&MFD_ALLOW_SEALING == 0:
			n.Seals.Store(F_SEAL_SEAL)
		}
		f := NewFile(&regFile{ino: n}, n, O_RDWR, "/memfd:"+name+" (deleted)")
		return t.newFD(f, flags&MFD_CLOEXEC != 0), true
	case SYS_INOTIFY_INIT1:
		return t.sysInotifyInit(i(a0)), true
	case SYS_INOTIFY_ADD_WATCH:
		return t.sysInotifyAddWatch(i(a0), a1, uint32(a2)), true
	case SYS_INOTIFY_RM_WATCH:
		return t.sysInotifyRmWatch(i(a0), int32(a1)), true
	}
	return 0, false
}

func (t *Thread) sysCopyFileRange(infd int, offIn uint64, outfd int, offOut uint64, count uint64) uint64 {
	in, err := t.getFile(infd)
	if err != nil {
		return errno(err)
	}
	defer in.DecRef()
	out, err := t.getFile(outfd)
	if err != nil {
		return errno(err)
	}
	defer out.DecRef()
	readOff := func(addr uint64, f *File) int64 {
		if addr == 0 {
			return f.Off
		}
		var b [8]byte
		t.P.MM.CopyIn(addr, b[:])
		return int64(binary.LittleEndian.Uint64(b[:]))
	}
	ro, wo := readOff(offIn, in), readOff(offOut, out)
	buf := make([]byte, min(count, 1<<20))
	var total uint64
	for total < count {
		n, _ := in.Ops.Pread(t, in, buf[:min(uint64(len(buf)), count-total)], ro)
		if n == 0 {
			break
		}
		w, err := out.Ops.Pwrite(t, out, buf[:n], wo)
		ro += int64(w)
		wo += int64(w)
		total += uint64(w)
		if err != nil || w < n {
			break
		}
	}
	writeOff := func(addr uint64, f *File, v int64) {
		if addr == 0 {
			f.mu.Lock()
			f.Off = v
			f.mu.Unlock()
			return
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], uint64(v))
		t.P.MM.CopyOut(addr, b[:])
	}
	writeOff(offIn, in, ro)
	writeOff(offOut, out, wo)
	return total
}

// resolvedPath is the path of n, which a lookup of p just found: that of a
// directory (which knows its parent), or of the directory where the lookup
// ended and the name there; "" if neither is known.
func (t *Thread) resolvedPath(dirfd int, p string, n *vfs.Inode) string {
	if strings.HasPrefix(p, "/proc/") {
		// A magic link (/proc/self/exe, cwd): what it reads as.
		if l, err := t.lookupAt(dirfd, p, false, 0); err == nil && l.Magic != nil && l.GenLink != nil {
			if s := l.GenLink(); strings.HasPrefix(s, "/") {
				return s
			}
		}
	}
	// By the way to it, through the mounts in this namespace: Path, going
	// up from n, names a directory bound in several places by any of them
	// (Android's /storage is /mnt/user/0, also at /mnt/installer/0), and
	// system_server took the app's path for none of its own (Camera's
	// StorageManager.mkdirs failed, and the app with it).
	if start, err := t.startDir(dirfd, p); err == nil {
		if at, m, err := t.walker().Canonical(start, t.absPath(dirfd, "."), p); err == nil && m == n {
			return at
		}
	}
	if n.IsDir() {
		return t.walker().Path(n)
	}
	if d := t.at.dir; d != nil && t.at.name != "" {
		if c := d.Child(t.at.name); c == n || c != nil && c.Mounted == n {
			return path.Join(t.walker().Path(d), t.at.name)
		}
	}
	return ""
}

// underApex is real, a path of n, as under /apex if it is a flattened APEX's
// (/system/apex/NAME/...) that /apex/NAME shows. Android 14's image has
// them so (/apex/NAME a link to it), where apexd bind-mounts them on a
// device: paths stay under /apex, and Android's linker takes an APEX's
// programs' configuration by them. (Paths under /apex stay as they are.)
func (t *Thread) underApex(real string, n *vfs.Inode) string {
	rest, ok := strings.CutPrefix(real, "/system/apex/")
	if !ok || !t.P.k.Android {
		return real
	}
	if m, err := t.lookupAt(AT_FDCWD, "/apex/"+rest, true, 0); err == nil && m == n {
		return "/apex/" + rest
	}
	return real
}
