//go:build linux && amd64

package vm

// Guest code without a hypervisor ("sysemu"; docs/linux-without-kvm.md).
//
// Each guest thread's OS thread traces a stub process of its own and runs
// the guest's code in it. The stub has nothing but a trampoline page at
// seTrampVA, which holds a system call instruction, and mappings of guest
// RAM, a memfd, that follow the guest's page tables like a TLB: they are
// made when the stub faults, and all removed on a flush.
//
// The guest always runs under PTRACE_SYSEMU, so no system call it makes is
// executed; the stub stops at its entry instead. Exceptions are signals,
// which stop the stub before they are delivered and are then discarded. The
// stub executes system calls only for bacon: the registers point at the
// trampoline and the stub continues with PTRACE_SYSCALL (seStub.call). A
// seccomp filter kills it should anything else ever run.
//
// ptrace only accepts requests from the thread that traces, so stubs belong
// to OS threads, not to VPs: a VP that a thread binds uses that thread's
// stub. Guest threads keep their OS thread locked for life (kernel.Thread),
// so a stub mostly serves one guest thread.
//
// This file has nothing specific to x86-64; it is built for amd64 only
// until sysemu_linux_arm64.go exists. The architecture provides, in
// sysemu_linux_<arch>.go:
//
//	type seRegs                              // NT_PRSTATUS
//	func (*seRegs) pc() uint64
//	func (*seRegs) setCall(ip, nr uint64, args []uint64) // also: no system call in progress
//	func (*seRegs) noSyscall()               // before registers are written
//	const seTrampVA, seELFMachine, seAuditArch, seMaxInsn
//	var seSyscallInsn, seTrapInsn []byte
//	func seLookup(mem *PhysMem, root, va uint64) (pa uint64, prot int)

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// seCancelSig is what cancelVP sends a stub.
const seCancelSig = unix.SIGUSR1

// si_code values.
const (
	segvMapErr    = 1
	segvAccErr    = 2
	busAdrAln     = 1
	fpeIntDivCode = 1
)

const (
	ptraceSysemu   = 31 // PTRACE_SYSEMU (x86-64 and arm64)
	ptraceSysGood  = 0x80
	syscallOpEntry = 1 // ptrace_syscall_info.op
	syscallOpExit  = 2
)

// Descriptors of the stub.
const (
	seFDCode = 3 // its executable, also mapped as the trampoline
	seFDRAM  = 4 // guest RAM
)

// The stub's executable: one page, loaded at seELFBase, that is also the
// trampoline (mapped at seTrampVA).
const (
	seELFBase   = 0x40_0000
	seCodeOff   = 0x80  // system call instruction, then a trap
	seMaskOff   = 0x100 // 8 zero bytes: an empty signal mask
	seProgOff   = 0x108 // struct sock_fprog
	seFilterOff = 0x120 // its instructions
	sePage      = 0x1000
)

// seTrampIP is where the trampoline's system call instruction is.
const seTrampIP = seTrampVA + seCodeOff

// seImage builds the stub's executable.
func seImage() []byte {
	b := make([]byte, sePage)
	le := binary.LittleEndian
	copy(b, "\x7fELF\x02\x01\x01")
	le.PutUint16(b[16:], 2) // ET_EXEC
	le.PutUint16(b[18:], seELFMachine)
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
	copy(b[seCodeOff:], append(append([]byte{}, seSyscallInsn...), seTrapInsn...))
	f := seFilter()
	le.PutUint16(b[seProgOff:], uint16(len(f)))
	le.PutUint64(b[seProgOff+8:], seELFBase+seFilterOff)
	for i, ins := range f {
		o := seFilterOff + 8*i
		le.PutUint16(b[o:], ins.Code)
		b[o+2], b[o+3] = ins.Jt, ins.Jf
		le.PutUint32(b[o+4:], ins.K)
	}
	return b
}

// seFilter is the stub's seccomp filter: mmap, munmap and mprotect from the
// trampoline, nothing else. (Under PTRACE_SYSEMU, system calls stop before
// the filter, so it only sees those that would run.)
func seFilter() []unix.SockFilter {
	ip := uint64(seTrampIP + len(seSyscallInsn)) // the instruction after it
	ld := func(off uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: off}
	}
	jeq := func(k uint32, jt, jf uint8) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: k, Jt: jt, Jf: jf}
	}
	ret := func(k uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: k} }
	// struct seccomp_data: nr at 0, arch at 4, instruction_pointer at 8.
	return []unix.SockFilter{
		ld(4), jeq(seAuditArch, 0, 8),
		ld(8), jeq(uint32(ip), 0, 6),
		ld(12), jeq(uint32(ip>>32), 0, 4),
		ld(0), jeq(unix.SYS_MMAP, 3, 0), jeq(unix.SYS_MUNMAP, 2, 0), jeq(unix.SYS_MPROTECT, 1, 0),
		ret(unix.SECCOMP_RET_KILL_PROCESS),
		ret(unix.SECCOMP_RET_ALLOW),
	}
}

// seCode is the stub's executable in a read-only memfd, made once.
var seCode = sync.OnceValues(func() (*os.File, error) {
	fd, err := unix.MemfdCreate("bacon-stub", unix.MFD_CLOEXEC|unix.MFD_EXEC)
	if errors.Is(err, unix.EINVAL) { // before Linux 6.3
		fd, err = unix.MemfdCreate("bacon-stub", unix.MFD_CLOEXEC)
	}
	if err != nil {
		return nil, fmt.Errorf("vm: memfd for the stub: %w", err)
	}
	rw := os.NewFile(uintptr(fd), "bacon-stub")
	defer rw.Close()
	if _, err := rw.Write(seImage()); err != nil {
		return nil, err
	}
	// execve refuses a file that is open for writing.
	return os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
})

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

// seMachine is the part of a Machine without a hypervisor.
type seMachine struct {
	ram   *os.File
	mu    sync.Mutex
	stubs map[int]*seStub // by the thread that traces them
	vps   []atomic.Pointer[seStub]

	st  *stMachine // systrap (systrap_linux.go); nil: ptrace
	ctx []*seStub  // systrap: the VPs' registers
}

// newSE prepares guest RAM in a memfd.
// With sys, guest code runs under systrap rather than ptrace.
func newSE(cfg Config, sys bool) (*seMachine, *PhysMem, error) {
	if _, err := seCode(); err != nil {
		return nil, nil, err
	}
	fd, err := unix.MemfdCreate("bacon-ram", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, nil, fmt.Errorf("vm: memfd for guest RAM: %w", err)
	}
	f := os.NewFile(uintptr(fd), "bacon-ram")
	if err := f.Truncate(int64(cfg.RAM)); err != nil {
		f.Close()
		return nil, nil, err
	}
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	mem.ram = seRAM{f}
	sm := &seMachine{ram: f, stubs: map[int]*seStub{}, vps: make([]atomic.Pointer[seStub], cfg.VCPU)}
	if sys {
		sm.ctx = make([]*seStub, cfg.VCPU)
		if err := newST(sm); err != nil {
			f.Close()
			return nil, nil, err
		}
	}
	return sm, mem, nil
}

func (sm *seMachine) close() {
	if sm.st != nil {
		sm.st.close()
	}
	sm.mu.Lock()
	for _, s := range sm.stubs {
		s.kill()
	}
	sm.stubs = nil
	sm.mu.Unlock()
	sm.ram.Close()
}

// bind locks the calling goroutine to its thread and returns the thread's
// stub for VP idx.
func (sm *seMachine) bind(idx uint32) (*seStub, error) {
	if sm.st != nil {
		s := sm.stBind(idx)
		s.base = sm.st.base
		return s, nil
	}
	runtime.LockOSThread()
	tid := unix.Gettid()
	sm.mu.Lock()
	s := sm.stubs[tid]
	sm.mu.Unlock()
	if s != nil && s.getRegs() != nil {
		// The thread is new and has the number of one that ended; its stub
		// was killed with it.
		s.kill()
		s = nil
	}
	if s == nil {
		var err error
		if s, err = sm.newStub(); err != nil {
			runtime.UnlockOSThread()
			return nil, err
		}
		sm.mu.Lock()
		sm.stubs[tid] = s
		sm.mu.Unlock()
	}
	s.owner = nil // whatever is mapped may be stale
	s.canceled = false
	sm.vps[idx].Store(s)
	return s, nil
}

func (sm *seMachine) unbind(v *VCPU, idx uint32) {
	if sm.st != nil {
		sm.stUnbind(v)
		return
	}
	sm.vps[idx].Store(nil)
	runtime.UnlockOSThread()
}

// cancel makes VP idx stop running guest code. If it is not running, its
// next run stops at once, like a KVM_RUN with immediate_exit.
func (sm *seMachine) cancel(idx uint32) {
	if sm.st != nil {
		sm.stCancel(idx)
		return
	}
	if s := sm.vps[idx].Load(); s != nil {
		unix.Kill(s.pid, seCancelSig)
	}
}

// seStub is a process that runs guest code, traced by one OS thread.
type seStub struct {
	pid   int
	base  seRegs // at its start: the segment registers for user mode
	regs  seRegs // the guest's, while it is stopped
	dirty bool   // regs must be written before it continues

	mapped map[uint64]int // page -> what it is mapped with (PROT_*)
	root   uint64         // the address space whose pages are mapped
	owner  *VCPU          // the last to run; nil: mappings may be stale
	gen    uint64         // the owner's FlushGen when they were last brought up to date

	canceled bool // a cancel came during a stop of bacon's own
	dead     bool

	sys *stVP // systrap: this is a VP's registers, not a process
}

// newStub starts a stub, traced by the calling thread.
func (sm *seMachine) newStub() (*seStub, error) {
	code, _ := seCode()
	none := ^uintptr(0)
	pid, err := syscall.ForkExec(fmt.Sprintf("/proc/self/fd/%d", seFDCode), []string{"bacon-stub"}, &syscall.ProcAttr{
		Env:   []string{},
		Files: []uintptr{none, none, none, code.Fd(), sm.ram.Fd()},
		Sys:   &syscall.SysProcAttr{Ptrace: true, Pdeathsig: syscall.SIGKILL},
	})
	if err != nil {
		return nil, fmt.Errorf("vm: start the stub: %w", err)
	}
	s := &seStub{pid: pid, mapped: map[uint64]int{}}
	if err := s.setup(); err != nil {
		s.kill()
		return nil, fmt.Errorf("vm: stub: %w", err)
	}
	return s, nil
}

// setup empties the stub, which is stopped after its execve, except for the
// trampoline, and locks it down.
func (s *seStub) setup() error {
	if ws, err := s.wait(); err != nil {
		return err
	} else if ws.StopSignal() != unix.SIGTRAP {
		return fmt.Errorf("stopped by %v after exec", ws.StopSignal())
	}
	if err := ptraceVal(unix.PTRACE_SETOPTIONS, s.pid, unix.PTRACE_O_TRACESYSGOOD|unix.PTRACE_O_EXITKILL); err != nil {
		return err
	}
	if err := s.getRegs(); err != nil {
		return err
	}
	s.base = s.regs
	ip := uint64(seELFBase + seCodeOff)
	steps := []struct {
		ip, nr uint64
		args   []uint64
		want   uint64
	}{
		{ip, unix.SYS_RT_SIGPROCMASK, []uint64{unix.SIG_SETMASK, seELFBase + seMaskOff, 0, 8}, 0},
		{ip, unix.SYS_MMAP, []uint64{seTrampVA, sePage, unix.PROT_READ | unix.PROT_EXEC, unix.MAP_SHARED | unix.MAP_FIXED, seFDCode, 0}, seTrampVA},
		{ip, unix.SYS_PRCTL, []uint64{unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0}, 0},
		{ip, unix.SYS_SECCOMP, []uint64{unix.SECCOMP_SET_MODE_FILTER, 0, seELFBase + seProgOff}, 0},
		// The executable, stack, vDSO: all of it goes.
		{seTrampIP, unix.SYS_MUNMAP, []uint64{0, seTrampVA}, 0},
	}
	for _, st := range steps {
		r, err := s.call(st.ip, st.nr, st.args...)
		if err != nil {
			return fmt.Errorf("system call %d: %w", st.nr, err)
		}
		if r != st.want {
			return fmt.Errorf("system call %d returned %#x", st.nr, r)
		}
	}
	return nil
}

func (s *seStub) kill() {
	if !s.dead {
		s.dead = true
		unix.Kill(s.pid, unix.SIGKILL)
		// Any thread of the process may reap it.
		var ws unix.WaitStatus
		for {
			if _, err := unix.Wait4(s.pid, &ws, unix.WALL, nil); err != unix.EINTR {
				break
			}
		}
	}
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

func (s *seStub) getRegs() error {
	iov := unix.Iovec{Base: (*byte)(unsafe.Pointer(&s.regs))}
	iov.SetLen(int(unsafe.Sizeof(s.regs)))
	return ptrace(unix.PTRACE_GETREGSET, s.pid, unix.NT_PRSTATUS, unsafe.Pointer(&iov))
}

func (s *seStub) putRegs() error {
	s.regs.noSyscall()
	iov := unix.Iovec{Base: (*byte)(unsafe.Pointer(&s.regs))}
	iov.SetLen(int(unsafe.Sizeof(s.regs)))
	return ptrace(unix.PTRACE_SETREGSET, s.pid, unix.NT_PRSTATUS, unsafe.Pointer(&iov))
}

// cont writes the registers if they changed and continues the stub,
// discarding the signal it stopped for, if any.
func (s *seStub) cont(req int) error {
	if s.dirty {
		if err := s.putRegs(); err != nil {
			return err
		}
		s.dirty = false
	}
	return ptraceVal(req, s.pid, 0)
}

// wait waits for the stub to stop.
func (s *seStub) wait() (unix.WaitStatus, error) {
	var ws unix.WaitStatus
	for {
		_, err := unix.Wait4(s.pid, &ws, unix.WALL, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return ws, fmt.Errorf("vm: wait for stub %d: %w", s.pid, err)
		}
		break
	}
	if !ws.Stopped() {
		s.dead = true
		if ws.Signaled() {
			return ws, fmt.Errorf("vm: stub %d killed by %v (seccomp: it ran a system call)", s.pid, ws.Signal())
		}
		return ws, fmt.Errorf("vm: stub %d exited (%d)", s.pid, ws.ExitStatus())
	}
	return ws, nil
}

// call makes the stub execute system call nr at ip (the trampoline, or the
// executable before setup removes it). The guest's registers stay as they
// were.
func (s *seStub) call(ip, nr uint64, args ...uint64) (uint64, error) {
	saved := s.regs
	defer func() { s.regs, s.dirty = saved, true }()
	s.regs.setCall(ip, nr, args)
	s.dirty = true
	entered := false
	for {
		if err := s.cont(unix.PTRACE_SYSCALL); err != nil {
			return 0, err
		}
		ws, err := s.wait()
		if err != nil {
			return 0, err
		}
		switch sig := ws.StopSignal(); sig {
		case unix.SIGTRAP | ptraceSysGood:
		case seCancelSig:
			s.canceled = true
			continue
		default:
			return 0, fmt.Errorf("signal %v during a system call of bacon's", sig)
		}
		// Coming from a stop at the entry of a guest's system call,
		// the stub first stops at its exit.
		var info [88]byte
		if err := ptrace(unix.PTRACE_GET_SYSCALL_INFO, s.pid, uintptr(len(info)), unsafe.Pointer(&info)); err != nil {
			return 0, err
		}
		switch info[0] {
		case syscallOpEntry:
			if pc := binary.LittleEndian.Uint64(info[8:]); pc != ip+uint64(len(seSyscallInsn)) {
				return 0, fmt.Errorf("system call at %#x, not %#x", pc, ip)
			}
			entered = true
		case syscallOpExit:
			if entered {
				r := binary.LittleEndian.Uint64(info[24:])
				if info[32] != 0 {
					return 0, unix.Errno(-int64(r))
				}
				return r, nil
			}
		}
	}
}

// unmapAll removes the guest's pages.
func (s *seStub) unmapAll() error {
	if len(s.mapped) == 0 {
		return nil
	}
	if _, err := s.call(seTrampIP, unix.SYS_MUNMAP, 0, seTrampVA); err != nil {
		return fmt.Errorf("vm: stub flush: %w", err)
	}
	clear(s.mapped)
	return nil
}

// seFlushRanges is how many changed ranges a flush removes one by one;
// with more, it removes everything.
const seFlushRanges = 16

// seFlush removes what changed in the address space since the stub was last
// brought up to date, or everything if that is not known. Without a
// hypervisor, every page that a flush removes costs a fault to map again.
func (v *VCPU) seFlush() error {
	s := v.stub
	if len(s.mapped) == 0 {
		return nil
	}
	var ranges [][2]uint64
	ok := v.TLB != nil && v.TLB.Invalidated(s.gen, func(start, end uint64) {
		ranges = append(ranges, [2]uint64{start, min(end, seTrampVA)})
	})
	if !ok || len(ranges) > seFlushRanges {
		return s.unmapAll()
	}
	for _, r := range ranges {
		var pages []uint64
		s.mappedIn(r[0], r[1], func(va uint64) { pages = append(pages, va) })
		if len(pages) == 0 {
			continue
		}
		if _, err := s.call(seTrampIP, unix.SYS_MUNMAP, r[0], r[1]-r[0]); err != nil {
			return fmt.Errorf("vm: stub flush: %w", err)
		}
		for _, va := range pages {
			delete(s.mapped, va)
		}
	}
	return nil
}

// mappedIn calls fn for the mapped pages in [start, end).
func (s *seStub) mappedIn(start, end uint64, fn func(va uint64)) {
	if start >= end {
		return
	}
	if (end-start)/pageSize < uint64(len(s.mapped)) {
		for va := start &^ pageMask; va < end; va += pageSize {
			if _, ok := s.mapped[va]; ok {
				fn(va)
			}
		}
		return
	}
	for va := range s.mapped {
		if va >= start && va < end {
			fn(va)
		}
	}
}

// seStop is why a guest stopped.
type seStop struct {
	syscall bool
	sig     unix.Signal
	code    int32  // si_code
	addr    uint64 // si_addr

	// Of a SIGSEGV with a fault address, as far as it can be told:
	write, exec bool
	present     bool // the page table entry is valid
	odd         bool // the access should have been possible
}

// seMapAround is how many pages around a fault are mapped with it if the
// page tables have them, in each direction.
const seMapAround = 16

// seRun runs v's guest code in its stub until a system call or an exception
// that bacon handles. Faults of pages that the guest's page tables allow are
// handled here.
func (v *VCPU) seRun(flush bool) (seStop, error) {
	s := v.stub
	if s.sys != nil {
		return v.stRun(flush)
	}
	if s.canceled {
		s.canceled = false
		return seStop{}, ErrCanceled
	}
	if s.owner != v || s.root != v.wantRoot {
		if err := s.unmapAll(); err != nil {
			return seStop{}, err
		}
		s.owner, s.root = v, v.wantRoot
	} else if flush {
		if err := v.seFlush(); err != nil {
			return seStop{}, err
		}
	}
	s.gen = v.FlushGen
	for {
		if err := s.cont(ptraceSysemu); err != nil {
			return seStop{}, fmt.Errorf("vm: continue stub: %w", err)
		}
		ws, err := s.wait()
		if err != nil {
			return seStop{}, err
		}
		if err := s.getRegs(); err != nil {
			return seStop{}, err
		}
		sig := ws.StopSignal()
		if sig == unix.SIGTRAP|ptraceSysGood {
			return seStop{syscall: true}, nil
		}
		st := seStop{sig: sig}
		switch sig {
		case seCancelSig:
			return st, ErrCanceled
		case unix.SIGSEGV, unix.SIGBUS, unix.SIGILL, unix.SIGFPE, unix.SIGTRAP:
		default:
			continue // not for the guest (SIGSTOP...)
		}
		var si [128]byte
		if err := ptrace(unix.PTRACE_GETSIGINFO, s.pid, 0, unsafe.Pointer(&si)); err != nil {
			return st, err
		}
		st.code = int32(binary.LittleEndian.Uint32(si[8:]))
		st.addr = binary.LittleEndian.Uint64(si[16:])
		if sig == unix.SIGSEGV && (st.code == segvMapErr || st.code == segvAccErr) {
			fixed, err := v.seFault(&st)
			if err != nil {
				return st, err
			}
			if fixed {
				if s.canceled {
					s.canceled = false
					return st, ErrCanceled
				}
				continue
			}
		}
		return st, nil
	}
}

// seFault decides what access st was and maps the page if the page tables
// allow it. siginfo does not say whether the access was a read or a write,
// so the mappings tell: a page that is not mapped is read first; a fault on
// a page that is mapped read-only was a write; a fetch faults at the PC.
func (v *VCPU) seFault(st *seStop) (bool, error) {
	s := v.stub
	page := st.addr &^ pageMask
	pc := s.regs.pc()
	near := st.addr >= pc && st.addr-pc < seMaxInsn // perhaps the instruction itself
	prot, ok := s.mapped[page]
	if ok && st.code == segvMapErr {
		delete(s.mapped, page) // not there after all
		ok = false
	}
	switch {
	case !ok:
		st.exec = page == pc&^pageMask
	case near && prot&unix.PROT_EXEC == 0:
		st.exec = true
	case prot&unix.PROT_WRITE == 0:
		st.write = true
	default:
		st.odd = true
		return false, nil
	}
	if page >= seTrampVA {
		st.odd = true
		return false, nil
	}
	need := unix.PROT_READ
	if st.write {
		need = unix.PROT_WRITE
	}
	if st.exec {
		need = unix.PROT_EXEC
	}
	pa, have := seLookup(v.m.Mem, s.root, page)
	st.present = have != 0
	if have&need == 0 {
		return false, nil
	}
	return true, v.seMap(page, pa, have)
}

// seMap maps page at pa, and the pages around it that the page tables map
// with the same rights to the pages next to pa.
func (v *VCPU) seMap(page, pa uint64, prot int) error {
	s, mem := v.stub, v.m.Mem
	if pa < mem.Base || pa >= mem.Base+mem.Size {
		return fmt.Errorf("vm: guest page %#x is at PA %#x, outside RAM (not supported without KVM)", page, pa)
	}
	same := func(va, want uint64) bool {
		if _, ok := s.mapped[va]; ok || va >= seTrampVA {
			return false
		}
		p, r := seLookup(mem, s.root, va)
		return r == prot && p == want
	}
	lo, hi := page, page+pageSize
	for n := 0; n < seMapAround && lo >= pageSize && pa-(page-lo) > mem.Base && same(lo-pageSize, pa-(page-lo)-pageSize); n++ {
		lo -= pageSize
	}
	for n := 0; n < seMapAround && pa+(hi-page) < mem.Base+mem.Size && same(hi, pa+(hi-page)); n++ {
		hi += pageSize
	}
	off := pa - (page - lo) - mem.Base
	r, err := s.call(seTrampIP, unix.SYS_MMAP, lo, hi-lo, uint64(prot), unix.MAP_SHARED|unix.MAP_FIXED, seFDRAM, off)
	if err != nil {
		return fmt.Errorf("vm: map guest page %#x: %w", page, err)
	}
	if r != lo {
		return fmt.Errorf("vm: guest page %#x mapped at %#x", lo, r)
	}
	for va := lo; va < hi; va += pageSize {
		s.mapped[va] = prot
	}
	return nil
}

const pageMask = pageSize - 1
