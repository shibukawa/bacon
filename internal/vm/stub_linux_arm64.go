package vm

// The ptrace backend on arm64 (docs/linux-without-kvm.md): guest code runs
// natively in stub processes that bacon traces, without KVM. It is the
// interpreter backend (interp_arm64.go) with a native engine, as on macOS
// and Windows (stub_arm64.go): the registers live in the interpreter's
// CPU, and run hands them to a stub.
//
// A stub has nothing but a trampoline page at lxTrampVA, whose first
// instructions are an svc and a brk, and mappings of guest RAM, a memfd,
// that follow the guest's page tables like a TLB. The guest's code is
// mapped as it is: unlike macOS and Windows, Linux lets a process have
// pages both writable and executable, keeps TPIDR_EL0 for its thread, and
// lets bacon take its system calls.
//
// The stub's seccomp filter makes every system call stop for its tracer
// (SECCOMP_RET_TRACE). One of the guest's is then skipped (the system call
// number set to -1) and handed to the kernel; bacon's own, made at the
// trampoline to map memory, are let through. (PTRACE_SYSEMU, which the x86
// backend uses, would do, but at a stop at a system call's entry arm64
// Linux reports x7 as 0 and puts its value back afterwards, whatever bacon
// writes there.) Exceptions are signals, which stop the stub before they
// are delivered and are then discarded.
//
// ptrace only takes requests from the thread that traces, so stubs belong
// to OS threads, as on x86 (sysemu_linux.go): a VP that a thread binds uses
// that thread's stub, and guest threads keep their OS thread locked for
// life.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
)

const (
	blockSize = 4096 // the host's page
	blockMask = blockSize - 1

	// lxTrampVA is the last page a process can have with 48-bit
	// addresses (TASK_SIZE is 1<<48). The guest cannot use it natively.
	lxTrampVA = 1<<48 - blockSize
	// lxTrampOff is where the trampoline is in the stub's executable: a
	// page of its own, so that the guest finds nothing else in it
	// (zeros, udf #0).
	lxTrampOff = sePage

	lxCancelSig = unix.SIGUSR1

	shadowSize = 0 // no shadowCache

	ntARMTLS        = 0x401 // NT_ARM_TLS
	ntARMSystemCall = 0x404 // NT_ARM_SYSTEM_CALL
	trapBrkpt       = 1     // TRAP_BRKPT

	// PR_PAC_APIAKEY, APIBKEY, APDAKEY, APDBKEY: the keys a process may
	// turn off (not the generic one, which only PACGA uses).
	lxPACKeys = 0xF

	insnSVC0 = 0xD4000001 // svc #0
	insnBRK0 = 0xD4200000 // brk #0
)

// stubSpan is the range of guest addresses that stubs can map (from
// mmap_min_addr to the trampoline), set by lxHost.
var stubSpan = [2]uint64{0x10000, lxTrampVA}

// interpLayout lays the interpreter's memory out as usual.
func interpLayout(mem *PhysMem) {}

// sharedMem is memory to share with stubs: a memfd. Linux stubs need none
// (no shadowCache, no windows); it is here for stub_arm64.go.
type sharedMem = *os.File

func newSharedMem(size uint64) (sharedMem, []byte, error) {
	return nil, nil, errors.New("vm: no shared memory for stubs on Linux")
}

func freeSharedMem(f sharedMem, b []byte) {}

// rewriteCode leaves the guest's code as it is: its system calls are
// traced.
func rewriteCode(b []byte, svc func(off int) (uint32, bool), branch func(off int, w uint32) (uint32, bool)) {
}

func thunkFor(w uint32) (off int64, call, ok bool) { return 0, false, false }

// lxImage is the stub's executable: the code of setup and the seccomp
// filter in the first page (loaded), the trampoline in the second.
func lxImage() []byte {
	le := binary.LittleEndian
	code := make([]byte, 8)
	le.PutUint32(code[0:], insnSVC0)
	le.PutUint32(code[4:], insnBRK0)
	ld := unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4} // seccomp_data.arch
	filter := []unix.SockFilter{
		ld,
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.AUDIT_ARCH_AARCH64, Jt: 0, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_TRACE},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_KILL_PROCESS},
	}
	b := seImage(183, code, filter) // EM_AARCH64
	tramp := make([]byte, sePage)
	copy(tramp, code)
	return append(b, tramp...)
}

// lxHostInfo is what the host allows, found once.
type lxHostInfo struct {
	code *os.File // the stub's executable
}

var lxHost = sync.OnceValues(func() (lxHostInfo, error) {
	if p := os.Getpagesize(); p != blockSize {
		return lxHostInfo{}, fmt.Errorf("vm: the ptrace backend needs a kernel with 4 KB pages (this one has %d KB)", p>>10)
	}
	// The trampoline must fit: 48-bit addresses for processes.
	p, _, e := unix.RawSyscall6(unix.SYS_MMAP, lxTrampVA, blockSize, unix.PROT_NONE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_FIXED_NOREPLACE, ^uintptr(0), 0)
	var err error
	if e != 0 {
		err = e
	}
	switch {
	case err == nil:
		unix.RawSyscall(unix.SYS_MUNMAP, p, blockSize, 0)
		if p != lxTrampVA { // no MAP_FIXED_NOREPLACE (before Linux 4.17): a hint
			return lxHostInfo{}, fmt.Errorf("vm: the ptrace backend needs 48-bit addresses for processes (got %#x for %#x)", p, uint64(lxTrampVA))
		}
	case err == unix.EEXIST: // taken here, so there
	default:
		return lxHostInfo{}, fmt.Errorf("vm: the ptrace backend needs 48-bit addresses for processes: %w", err)
	}
	if lo := mmapMinAddr(); lo > stubSpan[0] {
		stubSpan[0] = lo
	}
	code, err := seCodeFile(lxImage())
	if err != nil {
		return lxHostInfo{}, err
	}
	return lxHostInfo{code: code}, nil
})

// mmapMinAddr is the lowest address a process may map (vm.mmap_min_addr),
// in whole pages.
func mmapMinAddr() uint64 {
	f, err := os.Open("/proc/sys/vm/mmap_min_addr")
	if err != nil {
		return 0
	}
	defer f.Close()
	s, _ := bufio.NewReader(f).ReadString('\n')
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return (n + blockMask) &^ blockMask
}

// lxMachine is the ptrace backend's part of a Machine.
type lxMachine struct {
	ram    *os.File
	shared seShared
	mem    *PhysMem
	mu     sync.Mutex
	stubs  map[int]*lxStub // by the thread that traces them
	vps    []atomic.Pointer[lxStub]
}

// newLxMachine makes a machine whose guest code runs in traced stubs.
func newLxMachine(cfg Config) (*Machine, error) {
	if _, err := lxHost(); err != nil {
		return nil, err
	}
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	cfg.RAM = (cfg.RAM + commitChunk - 1) &^ (commitChunk - 1)
	f, mem, err := seRAMFile(cfg.RAM)
	if err != nil {
		return nil, err
	}
	mem.hintMin = stubSpan[0]
	shared, err := mem.attachSE(cfg.Shared, 1<<40)
	if err != nil {
		mem.Close()
		f.Close()
		return nil, err
	}
	lm := &lxMachine{ram: f, shared: shared, mem: mem, stubs: map[int]*lxStub{}, vps: make([]atomic.Pointer[lxStub], cfg.VCPU)}
	m := &Machine{Mem: mem, tcr: arm64.TCR(arm64.IPSForBits(40))}
	m.ip = &ipMachine{slots: make([]atomic.Pointer[ipVP], cfg.VCPU)}
	m.st = lm
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

func (lm *lxMachine) close() {
	lm.mu.Lock()
	for _, s := range lm.stubs {
		s.kill()
	}
	lm.stubs = nil
	lm.mu.Unlock()
	lm.shared.win.close()
}

// bind locks the calling goroutine to its thread and returns the thread's
// stub for VP idx.
func (lm *lxMachine) bind(idx uint32) (*lxStub, error) {
	runtime.LockOSThread()
	tid := unix.Gettid()
	lm.mu.Lock()
	s := lm.stubs[tid]
	lm.mu.Unlock()
	if s != nil && s.readRegs() != nil {
		// The thread is new and has the number of one that ended; its stub
		// was killed with it.
		s.kill()
		s = nil
	}
	if s == nil {
		var err error
		if s, err = lm.newStub(); err != nil {
			runtime.UnlockOSThread()
			return nil, err
		}
		lm.mu.Lock()
		lm.stubs[tid] = s
		lm.mu.Unlock()
	}
	lm.vps[idx].Store(s)
	return s, nil
}

func (lm *lxMachine) unbind(idx uint32) {
	lm.vps[idx].Store(nil)
	runtime.UnlockOSThread()
}

// cancel kicks VP idx's stub out of guest code; the CPU's cancel says why.
func (lm *lxMachine) cancel(idx uint32) {
	if s := lm.vps[idx].Load(); s != nil {
		unix.Kill(s.pid, lxCancelSig)
	}
}

// lxStub is a process that runs guest code, traced by one OS thread.
type lxStub struct {
	stubMaps
	lm  *lxMachine
	pid int

	regs   unix.PtraceRegs // what the thread has, if regsOK
	regsOK bool
	tls    uint64 // TPIDR_EL0 of the thread, if tlsOK
	tlsOK  bool

	owner    *ipVP  // the last to run; the mappings belong to its address space
	as       TLBLog // that address space, where the vCPU has it
	root     uint64
	retryMap uint64 // where the last fault for the kernel was
	err      error  // a mapping failed: the stub is not what bacon thinks
	dead     bool
}

// newStub starts a stub, traced by the calling thread.
func (lm *lxMachine) newStub() (*lxStub, error) {
	host, _ := lxHost()
	pid, err := syscall.ForkExec(fmt.Sprintf("/proc/self/fd/%d", seFDCode), []string{"bacon-stub"}, &syscall.ProcAttr{
		Env:   []string{},
		Files: lm.shared.files(host.code, lm.ram),
		Sys:   &syscall.SysProcAttr{Ptrace: true, Pdeathsig: syscall.SIGKILL},
	})
	if err != nil {
		return nil, fmt.Errorf("vm: start the stub: %w", err)
	}
	s := &lxStub{lm: lm, pid: pid}
	s.stubMaps.init(s, nil, pid)
	if err := s.setup(); err != nil {
		s.kill()
		return nil, fmt.Errorf("vm: stub: %w", err)
	}
	return s, nil
}

// setup empties the stub, which is stopped after its execve, except for the
// trampoline, and locks it down.
func (s *lxStub) setup() error {
	if ws, err := s.wait(); err != nil {
		return err
	} else if ws.StopSignal() != unix.SIGTRAP {
		return fmt.Errorf("stopped by %v after exec", ws.StopSignal())
	}
	if err := ptraceVal(unix.PTRACE_SETOPTIONS, s.pid, unix.PTRACE_O_TRACESECCOMP|unix.PTRACE_O_EXITKILL); err != nil {
		return err
	}
	if err := s.readRegs(); err != nil {
		return err
	}
	ip := uint64(seELFBase + seCodeOff)
	steps := []struct {
		ip, nr   uint64
		args     []uint64
		want     uint64
		optional bool // may fail (EINVAL)
	}{
		{ip, unix.SYS_RT_SIGPROCMASK, []uint64{unix.SIG_SETMASK, seELFBase + seMaskOff, 0, 8}, 0, false},
		{ip, unix.SYS_MMAP, []uint64{lxTrampVA, blockSize, unix.PROT_READ | unix.PROT_EXEC, unix.MAP_SHARED | unix.MAP_FIXED, seFDCode, lxTrampOff}, lxTrampVA, false},
		// Pointer authentication off: each process has keys of its own, so
		// a guest process's return addresses, signed in one stub, would
		// not authenticate in another (after a fork, or on another OS
		// thread). Without keys, PACIASP and AUTIASP do nothing, as on a
		// CPU without it (the guest's HWCAP does not have it). EINVAL: the
		// CPU has none, or Linux is older than 5.13.
		{ip, unix.SYS_PRCTL, []uint64{unix.PR_PAC_SET_ENABLED_KEYS, lxPACKeys, 0, 0, 0}, 0, true},
		{ip, unix.SYS_PRCTL, []uint64{unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0}, 0, false},
		{ip, unix.SYS_SECCOMP, []uint64{unix.SECCOMP_SET_MODE_FILTER, 0, seELFBase + seProgOff}, 0, false},
		// The executable, stack, vDSO: all of it goes.
		{lxTrampVA, unix.SYS_MUNMAP, []uint64{0, lxTrampVA}, 0, false},
	}
	for _, st := range steps {
		r, err := s.call(st.ip, st.nr, st.args...)
		if st.optional && err == unix.EINVAL {
			continue
		}
		if err != nil {
			return fmt.Errorf("system call %d: %w", st.nr, err)
		}
		if r != st.want {
			return fmt.Errorf("system call %d returned %#x", st.nr, r)
		}
	}
	return nil
}

func (s *lxStub) kill() {
	if !s.dead {
		s.dead = true
		if err := unix.Kill(s.pid, unix.SIGKILL); err != nil && err != unix.ESRCH {
			// It ends with the thread that traces it.
			fmt.Fprintf(os.Stderr, "bacon: stop stub %d: %v\n", s.pid, err)
			return
		}
		seWait4(s.pid) // any thread of the process may reap it
	}
}

// wait waits for the stub to stop.
func (s *lxStub) wait() (unix.WaitStatus, error) {
	ws, err := seWait4(s.pid)
	if err != nil {
		return ws, fmt.Errorf("vm: wait for stub %d: %w", s.pid, err)
	}
	if !ws.Stopped() {
		s.dead = true
		if ws.Signaled() {
			return ws, fmt.Errorf("vm: stub %d killed by %v", s.pid, ws.Signal())
		}
		return ws, fmt.Errorf("vm: stub %d exited (%d)", s.pid, ws.ExitStatus())
	}
	return ws, nil
}

// cont continues the stub, discarding the signal it stopped for, if any.
func (s *lxStub) cont() error { return ptraceVal(unix.PTRACE_CONT, s.pid, 0) }

func (s *lxStub) readRegs() error {
	s.regsOK = false
	if _, err := ptraceRegset(false, s.pid, unix.NT_PRSTATUS, unsafe.Pointer(&s.regs), int(unsafe.Sizeof(s.regs))); err != nil {
		return err
	}
	s.regsOK = true
	return nil
}

func (s *lxStub) writeRegs(r *unix.PtraceRegs) error {
	s.regsOK = false
	if _, err := ptraceRegset(true, s.pid, unix.NT_PRSTATUS, unsafe.Pointer(r), int(unsafe.Sizeof(*r))); err != nil {
		return err
	}
	s.regs, s.regsOK = *r, true
	return nil
}

// skipCall makes the system call the stub stopped at not run.
func (s *lxStub) skipCall() error {
	nr := int32(-1)
	_, err := ptraceRegset(true, s.pid, ntARMSystemCall, unsafe.Pointer(&nr), 4)
	return err
}

// call makes the stub execute system call nr at ip (the trampoline, or the
// executable before setup removes it). The thread's registers are lost;
// the guest's are in the CPU.
func (s *lxStub) call(ip, nr uint64, args ...uint64) (uint64, error) {
	r := s.regs
	r.Pc, r.Pstate = ip, 0
	r.Regs[8] = nr
	for i := 0; i < 6; i++ {
		r.Regs[i] = 0
		if i < len(args) {
			r.Regs[i] = args[i]
		}
	}
	if err := s.writeRegs(&r); err != nil {
		return 0, err
	}
	for {
		if err := s.cont(); err != nil {
			return 0, err
		}
		ws, err := s.wait()
		if err != nil {
			return 0, err
		}
		switch sig := ws.StopSignal(); {
		case sig == unix.SIGTRAP && ws.TrapCause() == unix.PTRACE_EVENT_SECCOMP:
			// Its entry (the filter is in place): let it run.
			if err := s.readRegs(); err != nil {
				return 0, err
			}
			if s.regs.Pc != ip+4 || s.regs.Regs[8] != nr {
				return 0, fmt.Errorf("system call %d at %#x, not %d at %#x", s.regs.Regs[8], s.regs.Pc-4, nr, ip)
			}
		case sig == unix.SIGTRAP:
			// The brk after it.
			if err := s.readRegs(); err != nil {
				return 0, err
			}
			if s.regs.Pc != ip+4 {
				return 0, fmt.Errorf("stopped at %#x, not past the system call at %#x", s.regs.Pc, ip)
			}
			ret := s.regs.Regs[0]
			if int64(ret) < 0 && int64(ret) >= -4095 {
				return 0, unix.Errno(-int64(ret))
			}
			return ret, nil
		case sig == lxCancelSig:
			// For the guest's code, which is not running: the CPU knows.
		default:
			return 0, fmt.Errorf("signal %v during a system call of bacon's", sig)
		}
	}
}

// The stubOS of a Linux stub.

func (s *lxStub) mappable(blk uint64) bool { return blk >= stubSpan[0] && blk < stubSpan[1] }

func (s *lxStub) runUnmappable(c *a64.CPU) *a64.Exception {
	switch pc := c.PC; {
	case pc < stubSpan[0]:
		return c.RunWithin(0, stubSpan[0])
	case pc >= stubSpan[1]:
		return c.RunWithin(stubSpan[1], ^uint64(0))
	}
	return nil
}

func (s *lxStub) regionOf(mem *PhysMem, pa uint64) (base, end uint64, ok bool) {
	_, base, end, _, ok = s.lm.shared.region(mem, pa)
	return base, end, ok
}

func (s *lxStub) mapRAM(lo, hi, pa uint64, prot int32) error {
	if s.err != nil {
		return s.err
	}
	fd, base, _, off, _ := s.lm.shared.region(s.lm.mem, pa)
	if prot&protExec != 0 {
		// Code that bacon wrote (a program loaded, a page copied) must be
		// fetched as it is now.
		for o := uint64(0); o < hi-lo; o += blockSize {
			b := s.lm.mem.Bytes(pa+o, blockSize)
			arm64.SyncICache(unsafe.Pointer(&b[0]), blockSize)
		}
	}
	if fd == seFDWindow {
		if err := s.lm.shared.mapWindow(s, s.lm.mem, lo, hi, pa, uint64(prot)); err != nil {
			return s.fail(fmt.Errorf("vm: map host memory at %#x: %w", lo, err))
		}
		return nil
	}
	// protRead, protWrite and protExec are PROT_READ, PROT_WRITE and
	// PROT_EXEC.
	r, err := s.call(lxTrampVA, unix.SYS_MMAP, lo, hi-lo, uint64(prot), unix.MAP_SHARED|unix.MAP_FIXED, fd, pa-base+off)
	if err != nil {
		return s.fail(fmt.Errorf("vm: map guest memory at %#x: %w", lo, err))
	}
	if r != lo {
		return s.fail(fmt.Errorf("vm: guest memory for %#x mapped at %#x", lo, r))
	}
	return nil
}

func (s *lxStub) mapShadow(blk, off uint64, prot int32) error {
	return errors.New("vm: no rewritten code on Linux")
}

func (s *lxStub) unmapRange(lo, hi uint64) {
	if s.err != nil {
		return
	}
	if _, err := s.call(lxTrampVA, unix.SYS_MUNMAP, lo, hi-lo); err != nil {
		s.fail(fmt.Errorf("vm: unmap guest memory at %#x: %w", lo, err))
	}
}

func (s *lxStub) unmapAll() {
	if len(s.mapped) > 0 {
		s.unmapRange(stubSpan[0], stubSpan[1])
	}
	clear(s.mapped)
	clear(s.ramOf)
}

func (s *lxStub) protect(lo, size uint64, prot int32) {
	if s.err != nil {
		return
	}
	if _, err := s.call(lxTrampVA, unix.SYS_MPROTECT, lo, size, uint64(prot)); err != nil {
		// It must not stay more accessible than it should be.
		for b := lo; b < lo+size; b += blockSize {
			delete(s.mapped, b)
			delete(s.ramOf, b)
		}
		s.unmapRange(lo, lo+size)
	}
}

func (s *lxStub) fail(err error) error {
	if s.err == nil {
		s.err = err
	}
	return err
}

func (s *lxStub) guestOf(b uint64) (uint64, bool)          { return b, false }
func (s *lxStub) aliasRanges(r [][2]uint64) [][2]uint64    { return r }
func (s *lxStub) sites(va uint64) *fastSites               { return nil }
func (s *lxStub) insnAt(p *ipVP, pc uint64) (uint32, bool) { return guestInsn(p, pc) }

// prepare brings the mappings up to date for p's address space.
func (s *lxStub) prepare(v *VCPU, p *ipVP) {
	same := s.root == p.bus.root
	if v.TLB != nil {
		// Its log tells what changed since the mappings were made, by
		// whichever vCPU.
		same = same && s.as == v.TLB
	} else {
		same = same && s.owner == p
	}
	if !same {
		s.unmapAll()
		s.owner, s.root, s.as = p, p.bus.root, v.TLB
		s.retryMap = 0
	} else if p.needFlush || s.gen != v.FlushGen {
		s.flushRanges(v, p)
	}
	p.needFlush = false
	s.gen = v.FlushGen
}

// getV implements nativeRunner: V, FPCR and FPSR from the thread.
func (s *lxStub) getV(c *a64.CPU) error {
	var fp [528]byte // struct user_fpsimd_state
	if _, err := ptraceRegset(false, s.pid, unix.NT_PRFPREG, unsafe.Pointer(&fp), len(fp)); err != nil {
		return fmt.Errorf("vm: stub vector registers: %w", err)
	}
	le := binary.LittleEndian
	for i := range c.V {
		c.V[i] = [2]uint64{le.Uint64(fp[16*i:]), le.Uint64(fp[16*i+8:])}
	}
	c.FPSR, c.FPCR = uint64(le.Uint32(fp[512:])), uint64(le.Uint32(fp[516:]))
	return nil
}

func (s *lxStub) setV(c *a64.CPU) error {
	var fp [528]byte
	le := binary.LittleEndian
	for i, q := range c.V {
		le.PutUint64(fp[16*i:], q[0])
		le.PutUint64(fp[16*i+8:], q[1])
	}
	le.PutUint32(fp[512:], uint32(c.FPSR))
	le.PutUint32(fp[516:], uint32(c.FPCR))
	_, err := ptraceRegset(true, s.pid, unix.NT_PRFPREG, unsafe.Pointer(&fp), len(fp))
	return err
}

// getX implements nativeRunner. The registers are read at every stop
// (xStale is never set), so this only reads them again.
func (s *lxStub) getX(c *a64.CPU) error {
	if err := s.readRegs(); err != nil {
		return err
	}
	s.fromRegs(c)
	return nil
}

// fromRegs takes the thread's registers into c.
func (s *lxStub) fromRegs(c *a64.CPU) {
	r := &s.regs
	copy(c.X[:31], r.Regs[:])
	c.SP, c.PC, c.NZCV = r.Sp, r.Pc, r.Pstate&0xF000_0000
}

// stopped takes the state of the thread that stopped into p: its
// registers and TPIDR_EL0 (the guest sets it itself); V stays in the
// thread until something wants it.
func (s *lxStub) stopped(p *ipVP) error {
	if err := s.readRegs(); err != nil {
		return err
	}
	s.fromRegs(&p.cpu)
	s.tlsOK = false
	if _, err := ptraceRegset(false, s.pid, ntARMTLS, unsafe.Pointer(&s.tls), 8); err != nil {
		return err
	}
	s.tlsOK = true
	p.cpu.TPIDR = s.tls
	p.vStale = true
	return nil
}

// load gives the thread p's state, as far as it does not have it.
func (s *lxStub) load(p *ipVP) error {
	c := &p.cpu
	var r unix.PtraceRegs
	copy(r.Regs[:], c.X[:31])
	r.Sp, r.Pc, r.Pstate = c.SP, c.PC, c.NZCV&0xF000_0000
	if s.regsOK {
		r.Pstate |= s.regs.Pstate &^ 0xF000_0000 // the kernel's (SSBS...)
	}
	if !s.regsOK || r != s.regs {
		if err := s.writeRegs(&r); err != nil {
			return err
		}
	}
	if !s.tlsOK || s.tls != c.TPIDR {
		s.tlsOK = false
		tls := c.TPIDR
		if _, err := ptraceRegset(true, s.pid, ntARMTLS, unsafe.Pointer(&tls), 8); err != nil {
			return err
		}
		s.tls, s.tlsOK = tls, true
	}
	if p.vDirty {
		p.syncV()
		if err := s.setV(c); err != nil {
			return err
		}
		p.vDirty, p.vStale = false, false
	}
	return nil
}

// inTramp reports whether pc is in the trampoline page, which the guest
// cannot have.
func inTramp(pc uint64) bool { return pc >= lxTrampVA && pc < lxTrampVA+blockSize }

// run implements nativeRunner: it runs p's guest code natively until
// something for the kernel.
func (s *lxStub) run(v *VCPU, p *ipVP) (*a64.Exception, error) {
	c := &p.cpu
	canceled := &a64.Exception{Kind: a64.ExcCanceled}
	s.prepare(v, p)
	if s.retryMap != 0 {
		// The kernel has dealt with the fault there (a page filled in, a
		// copy on write): map the block now rather than at the next fault.
		s.mapBlock(v, p, s.retryMap, s.retryMap&^blockMask == c.PC&^blockMask)
		s.retryMap = 0
	}
	if s.err != nil {
		return nil, s.err
	}
	for {
		if c.TakeCancel() {
			return canceled, nil
		}
		if err := s.load(p); err != nil {
			return nil, fmt.Errorf("vm: resume the stub: %w", err)
		}
		if err := s.cont(); err != nil {
			return nil, fmt.Errorf("vm: resume the stub: %w", err)
		}
		ws, err := s.wait()
		if err != nil {
			return nil, err
		}
		sig := ws.StopSignal()
		if sig == unix.SIGTRAP && ws.TrapCause() == unix.PTRACE_EVENT_SECCOMP {
			// A system call of the guest's: it must not run.
			if err := s.skipCall(); err != nil {
				return nil, err
			}
			if err := s.stopped(p); err != nil {
				return nil, err
			}
			c.PC -= 4
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: svc %d pc %#x x0-5 %#x\n", s.pid, c.X[8], c.PC, c.X[:6])
			}
			if inTramp(c.PC) {
				// The trampoline's: the guest's own instruction there is
				// interpreted.
				if x, err := s.emulate(v, p, true); err != nil || x != nil {
					return x, err
				}
				continue
			}
			return &a64.Exception{Kind: a64.ExcSVC}, nil
		}
		if sig == unix.SIGSYS {
			// The filter of bacon's own process (package lockdown), which
			// the stub has too, trapped a system call of the guest's
			// before the stub's saw it. The registers are as before it,
			// but for the PC.
			if err := s.stopped(p); err != nil {
				return nil, err
			}
			c.PC -= 4
			if inTramp(c.PC) {
				if x, err := s.emulate(v, p, true); err != nil || x != nil {
					return x, err
				}
				continue
			}
			return &a64.Exception{Kind: a64.ExcSVC}, nil
		}
		switch sig {
		case lxCancelSig:
			if !c.TakeCancel() {
				continue // a cancel for a run that has ended
			}
			// Where it was: GetRegs, the flush routine and signal
			// delivery go on from there.
			if err := s.stopped(p); err != nil {
				return nil, err
			}
			return canceled, nil
		case unix.SIGSEGV, unix.SIGBUS, unix.SIGILL, unix.SIGTRAP, unix.SIGFPE:
		default:
			continue // not for the guest (SIGINT for the terminal's group...)
		}
		var si [128]byte
		if err := ptrace(unix.PTRACE_GETSIGINFO, s.pid, 0, unsafe.Pointer(&si)); err != nil {
			return nil, err
		}
		code := int32(binary.LittleEndian.Uint32(si[8:]))
		addr := binary.LittleEndian.Uint64(si[16:])
		if err := s.stopped(p); err != nil {
			return nil, err
		}
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: %v code %d addr %#x pc %#x sp %#x lr %#x\n", s.pid, sig, code, addr, c.PC, c.SP, c.X[30])
		}
		e := stubExc{kind: excIllegal}
		switch {
		case inTramp(c.PC):
			// Not the guest's code: interpreted (below).
		case sig == unix.SIGSEGV && (code == segvMapErr || code == segvAccErr):
			e = stubExc{kind: excFault, addr: addr, acc: accUnknown}
		case sig == unix.SIGTRAP && code == trapBrkpt:
			e.kind = excTrap
		}
		// Anything else (an instruction Linux does not let the stub run,
		// an alignment fault...) is interpreted, which reports it as the
		// hardware would.
		var x *a64.Exception
		if e.kind == excIllegal {
			x, err = s.emulate(v, p, inTramp(c.PC))
		} else {
			x, err = s.handleExc(v, p, e)
		}
		if err == nil && s.err != nil {
			err = s.err
		}
		if x != nil && (x.Kind == a64.ExcDataAbort || x.Kind == a64.ExcInstAbort) {
			s.retryMap = x.Addr
		}
		if err != nil || x != nil {
			return x, err
		}
	}
}

// sys and message implement windowStub (sewindow_linux.go).
func (s *lxStub) sys(nr uint64, args ...uint64) (uint64, error) {
	return s.call(lxTrampVA, nr, args...)
}

func (s *lxStub) message(size int, msg func(addr uint64) []byte) (uint64, func() error, error) {
	return ptraceMessage(s.pid, s, msg)
}
