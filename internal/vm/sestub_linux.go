package vm

// What the backends without a hypervisor on Linux share (sysemu_linux.go on
// x86-64, stub_linux_arm64.go on arm64): the stub's executable, guest RAM
// in a memfd, and ptrace.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/pcache"
)

// si_code values.
const (
	segvMapErr    = 1
	segvAccErr    = 2
	busAdrAln     = 1
	fpeIntDivCode = 1
)

// Descriptors of the stub.
const (
	seFDCode = 3 // its executable, also mapped as the trampoline
	seFDRAM  = 4 // guest RAM
	// 5 and 6 are systrap's
	seFDShared = 7 // the shared page cache, read-only
	seFDRecv   = 8 // a socket from which it gets a host window (seWindows)

	// seFDWindow is that window while the stub maps it: the lowest
	// descriptor is what it gets, and it has none of the first three.
	seFDWindow = 0
)

// The stub's executable: one page, loaded at seELFBase, that is also the
// trampoline.
const (
	seELFBase   = 0x40_0000
	seCodeOff   = 0x80  // system call instruction, then a trap
	seMaskOff   = 0x100 // 8 zero bytes: an empty signal mask
	seProgOff   = 0x108 // struct sock_fprog
	seFilterOff = 0x120 // its instructions
	sePage      = 0x1000
)

// seImage builds the stub's executable for machine (EM_*): code at
// seCodeOff (a system call instruction and a trap), the seccomp filter at
// seFilterOff.
func seImage(machine uint16, code []byte, filter []unix.SockFilter) []byte {
	b := make([]byte, sePage)
	le := binary.LittleEndian
	copy(b, "\x7fELF\x02\x01\x01")
	le.PutUint16(b[16:], 2) // ET_EXEC
	le.PutUint16(b[18:], machine)
	le.PutUint32(b[20:], 1)
	le.PutUint64(b[24:], seELFBase+seCodeOff) // entry; never runs
	le.PutUint64(b[32:], 64)                  // program headers
	le.PutUint16(b[52:], 64)
	le.PutUint16(b[54:], 56)
	le.PutUint16(b[56:], 1)
	ph := b[64:]
	le.PutUint32(ph[0:], 1) // PT_LOAD
	le.PutUint32(ph[4:], 5) // R X
	le.PutUint64(ph[16:], seELFBase)
	le.PutUint64(ph[24:], seELFBase)
	le.PutUint64(ph[32:], sePage)
	le.PutUint64(ph[40:], sePage)
	le.PutUint64(ph[48:], sePage)
	copy(b[seCodeOff:], code)
	le.PutUint16(b[seProgOff:], uint16(len(filter)))
	le.PutUint64(b[seProgOff+8:], seELFBase+seFilterOff)
	for i, ins := range filter {
		o := seFilterOff + 8*i
		le.PutUint16(b[o:], ins.Code)
		b[o+2], b[o+3] = ins.Jt, ins.Jf
		le.PutUint32(b[o+4:], ins.K)
	}
	return b
}

// seCodeFile puts the stub's executable in a read-only memfd.
func seCodeFile(image []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("bacon-stub", unix.MFD_CLOEXEC|unix.MFD_EXEC)
	if errors.Is(err, unix.EINVAL) { // before Linux 6.3
		fd, err = unix.MemfdCreate("bacon-stub", unix.MFD_CLOEXEC)
	}
	if err != nil {
		return nil, fmt.Errorf("vm: memfd for the stub: %w", err)
	}
	rw := os.NewFile(uintptr(fd), "bacon-stub")
	defer rw.Close()
	if _, err := rw.Write(image); err != nil {
		return nil, err
	}
	// execve refuses a file that is open for writing.
	return os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
}

// seRAMFile makes a memfd for size bytes of guest RAM, and guest RAM backed
// by it.
func seRAMFile(size uint64) (*os.File, *PhysMem, error) {
	// Executable: stubs map guest code from it (a system may make memfds
	// without MFD_EXEC unexecutable, vm.memfd_noexec).
	fd, err := unix.MemfdCreate("bacon-ram", unix.MFD_CLOEXEC|unix.MFD_EXEC)
	if errors.Is(err, unix.EINVAL) { // before Linux 6.3
		fd, err = unix.MemfdCreate("bacon-ram", unix.MFD_CLOEXEC)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("vm: memfd for guest RAM: %w", err)
	}
	f := os.NewFile(uintptr(fd), "bacon-ram")
	if err := f.Truncate(int64(size)); err != nil {
		f.Close()
		return nil, nil, err
	}
	mem, err := NewPhysMem(RAMBase, size)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	mem.ram = seRAM{f}
	return f, mem, nil
}

// seShared is the part of guest physical memory that is the shared page
// cache. The stubs map it from the cache's own memfd.
type seShared struct {
	f   *os.File // nil: the machine has none
	off uint64   // of the data pages in it

	win *seWindows
}

// attachSE gives the stubs' machine the cache's pages. top is the end of the
// guest physical address space. It also sets up the windows (seWindows).
func (m *PhysMem) attachSE(c *pcache.Cache, top uint64) (seShared, error) {
	win, err := newSEWindows()
	if err != nil {
		return seShared{}, err
	}
	sh := seShared{win: win}
	noMap := func(uintptr, uint64, uint64, uint32) error { return nil }
	if c != nil {
		if f, off, ok := c.MapFile(); ok {
			if m.attachShared(c, top, noMap); m.shared != nil {
				sh.f, sh.off = f, off
			}
		}
	}
	// Stubs map a window as they touch it, and forget it with the guest's
	// page tables.
	m.setWindowHooks(noMap, func(uint64, uint64) error { return nil }, top)
	return sh, nil
}

// files are the descriptors of a new stub: its executable, RAM, what else
// the backend gives it (up to two), the cache and the windows' socket.
func (sh seShared) files(code, ram *os.File, more ...uintptr) []uintptr {
	none := ^uintptr(0)
	fds := append([]uintptr{none, none, none, code.Fd(), ram.Fd()}, more...)
	for len(fds) < seFDShared {
		fds = append(fds, none)
	}
	if sh.f != nil {
		fds = append(fds, sh.f.Fd())
	} else {
		fds = append(fds, none)
	}
	return append(fds, sh.win.recv.Fd())
}

// region tells what a stub maps for the guest physical page pa: a descriptor
// and the pages [base, end) that it has from off on. For seFDWindow the stub
// must first get the descriptor: mapWindow does it all.
func (sh seShared) region(m *PhysMem, pa uint64) (fd, base, end, off uint64, ok bool) {
	if pa >= m.Base && pa < m.Base+m.Size {
		return seFDRAM, m.Base, m.Base + m.Size, 0, true
	}
	if s := m.shared; sh.f != nil && s != nil && pa >= s.base && pa < s.base+s.size {
		return seFDShared, s.base, s.base + s.size, sh.off, true
	}
	if w := m.window(pa); w != nil && w.file != nil {
		return seFDWindow, w.PA, w.PA + w.Size, uint64(w.fileOff), true
	}
	return 0, 0, 0, 0, false
}

// seRAM backs guest RAM with a memfd (PhysMem.ram).
type seRAM struct{ f *os.File }

func (r seRAM) commit(addr unsafe.Pointer, off, size uint64) error {
	p, err := unix.MmapPtr(int(r.f.Fd()), int64(off), addr, uintptr(size),
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_FIXED)
	if err != nil {
		return fmt.Errorf("mmap(guest RAM %d at %#x): %w", size, off, err)
	}
	if p != addr {
		return fmt.Errorf("mmap moved %p to %p", addr, p)
	}
	return nil
}

func (r seRAM) decommit(addr unsafe.Pointer, off, size uint64) error {
	// The next commit maps the same range of the memfd again and takes its
	// pages as zero (ramChunk.zero), so they must not keep what they held.
	// Punching a hole reads back as zero; should it fail (on shmem it only
	// does for a sealed file), the pages are cleared instead.
	if err := unix.Fallocate(int(r.f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, int64(off), int64(size)); err != nil {
		clear(unsafe.Slice((*byte)(addr), size))
	}
	return hostDecommit(addr, size)
}

// ptrace makes a request with a pointer, which must be converted to a
// uintptr in the call of RawSyscall6 itself: buffers on the stack move when
// it grows.
func ptrace(req int, pid int, addr uintptr, data unsafe.Pointer) error {
	if _, _, e := unix.RawSyscall6(unix.SYS_PTRACE, uintptr(req), uintptr(pid), addr, uintptr(data), 0, 0); e != 0 {
		return e
	}
	return nil
}

// ptraceVal makes a request whose data is a value.
func ptraceVal(req int, pid int, data uintptr) error {
	if _, _, e := unix.RawSyscall6(unix.SYS_PTRACE, uintptr(req), uintptr(pid), 0, data, 0, 0); e != 0 {
		return e
	}
	return nil
}

// ptraceRegset reads (or, with set, writes) the register set nt of pid
// into (from) p, size bytes, and returns how many the kernel took.
func ptraceRegset(set bool, pid int, nt int, p unsafe.Pointer, size int) (int, error) {
	req := unix.PTRACE_GETREGSET
	if set {
		req = unix.PTRACE_SETREGSET
	}
	iov := unix.Iovec{Base: (*byte)(p)}
	iov.SetLen(size)
	err := ptrace(req, pid, uintptr(nt), unsafe.Pointer(&iov))
	return int(iov.Len), err
}

// seWait4 waits for pid to change state, again after EINTR.
func seWait4(pid int) (unix.WaitStatus, error) {
	var ws unix.WaitStatus
	for {
		_, err := unix.Wait4(pid, &ws, unix.WALL, nil)
		if err != unix.EINTR {
			return ws, err
		}
	}
}
