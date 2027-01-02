package pcache

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/hostos"
)

// The cache is a memfd: memory without a name in the file system, which the
// kernel frees when the last process that maps it ends, as Windows does with
// a section. Other processes find it through a list of the processes that
// hold it open, in the user's temporary directory: /proc/PID/fd/FD of a
// live one opens the same memory (only for this user). The list is read and
// written with the lock held.

// sharedPersists is false: the memory goes with the last process using it.
const osDefaultMB = 1024 // see DefaultMB

const sharedPersists = false

// holder is an entry of the list: a process and its descriptor of the memfd.
type holder struct {
	pid   uint32
	start uint64
	fd    int
}

func holdersPath(name string) string { return filepath.Join(os.TempDir(), name+"-holders") }

func readHolders(name string) []holder {
	f, err := os.Open(holdersPath(name))
	if err != nil {
		return nil
	}
	defer f.Close()
	var hs []holder
	s := bufio.NewScanner(f)
	for s.Scan() {
		var h holder
		if n, _ := fmt.Sscan(s.Text(), &h.pid, &h.start, &h.fd); n == 3 {
			hs = append(hs, h)
		}
	}
	return hs
}

func writeHolders(name string, hs []holder) error {
	var b strings.Builder
	for _, h := range hs {
		fmt.Fprintf(&b, "%d %d %d\n", h.pid, h.start, h.fd)
	}
	return hostos.WritePrivate(holdersPath(name), []byte(b.String()))
}

// openHeld opens the memfd of h if it is name's.
func openHeld(h holder, name string) int {
	fd, err := unix.Open(fmt.Sprintf("/proc/%d/fd/%d", h.pid, h.fd), unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1
	}
	if l, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd)); err != nil || l != "/memfd:"+name+" (deleted)" {
		unix.Close(fd)
		return -1
	}
	return fd
}

// mapShared maps the named cache, creating it with total bytes if no live
// process has it; a new one is zeroed. An existing one keeps its size. The
// descriptor stays open for other processes to find.
func mapShared(name, root string, total uint64) (unsafe.Pointer, error) {
	fd := -1
	var live []holder
	for _, h := range readHolders(name) {
		if !processAlive(h.pid, h.start) {
			continue
		}
		if fd < 0 {
			fd = openHeld(h, name)
		}
		live = append(live, h)
	}
	if fd < 0 {
		var err error
		// Executable: stubs map guest code from it (MapFile).
		fd, err = unix.MemfdCreate(name, unix.MFD_CLOEXEC|unix.MFD_EXEC)
		if errors.Is(err, unix.EINVAL) { // before Linux 6.3
			fd, err = unix.MemfdCreate(name, unix.MFD_CLOEXEC)
		}
		if err != nil {
			return nil, fmt.Errorf("pcache: memfd_create: %w", err)
		}
		if err := unix.Ftruncate(fd, int64(total)); err != nil {
			unix.Close(fd)
			return nil, fmt.Errorf("pcache: ftruncate: %w", err)
		}
		live = nil // theirs, if any, is not the one others will find
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("pcache: fstat: %w", err)
	}
	b, err := unix.Mmap(fd, 0, int(st.Size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("pcache: mmap: %w", err)
	}
	pid, start := self()
	// Without the list, this process still uses the cache, just alone.
	writeHolders(name, append(live, holder{pid, start, fd}))
	if f, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd)); err == nil {
		readOnly.Store(unsafe.Pointer(&b[0]), f)
	}
	return unsafe.Pointer(&b[0]), nil
}

// readOnly has a read-only descriptor of each mapped memfd, by its address.
var readOnly sync.Map

// MapFile returns the file of the cache, open only for reading, and where the
// data pages (DataHost) are in it, for processes without a hypervisor's
// mappings (package vm's stubs).
func (c *Cache) MapFile() (f *os.File, off uint64, ok bool) {
	v, ok := readOnly.Load(c.base)
	if !ok {
		return nil, 0, false
	}
	return v.(*os.File), c.u64(hDataOff), true
}

// recreateShared is not needed: a cache that no process uses is gone.
func recreateShared(name, root string, total uint64, old unsafe.Pointer) (unsafe.Pointer, error) {
	return old, nil
}
