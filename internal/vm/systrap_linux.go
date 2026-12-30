//go:build linux && amd64

package vm

// Guest code without a hypervisor and without ptrace while it runs
// ("systrap", docs/linux-without-kvm.md), as gVisor's systrap does it.
//
// A stub process (stProc) runs the guest's code with a seccomp filter that
// turns every system call into SIGSYS. Its handler of SIGSYS and of the
// signals of exceptions runs on an alternate stack in memory that bacon
// shares; it tells bacon through a word in that memory and waits, spinning
// for a while and then on a futex, until bacon has changed the signal frame.
// It returns through rt_sigreturn into the guest's code with the registers
// of the frame. No ptrace stop, no wait4, no SIGCHLD.
//
// The guest's code shares the process with the handler: it can jump into
// it and write the shared memory. Nothing that the stub reports is trusted,
// least of all that it is stopped. Two things follow:
//
//   - The stub's mappings never rely on the stub being stopped. A stub
//     belongs to one address space (stSpace), and when mappings of that
//     space are removed or restricted, they are removed from all its stubs
//     at once (mm.AddressSpace.Watch), before the pages can be reused, as
//     gVisor does. A stub never serves another address space; it is
//     killed with its own.
//   - Only a helper thread of the stub, which runs no guest code, maps and
//     unmaps: it reads requests from a page that the stub can only read,
//     and says that it is done by writing to a pipe that no other thread
//     can write to (its seccomp filter is not the guest thread's). The
//     results it leaves in the shared memory are only hints.
//
// What a stub reports about its own registers can be false, but those are
// the guest's own registers anyway.

import (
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
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The stub's address space ends with these pages; the guest's pages end
// below stLimit. They are above the highest place of the guest's signal
// trampoline (mm: StackTop + 0x8000).
const (
	stAltVA   = 0x7FFF_FFFF_9000 // alternate signal stack
	stAltSize = 3 * sePage
	stCtlVA   = 0x7FFF_FFFF_C000 // control words, read-write
	stReqVA   = 0x7FFF_FFFF_D000 // requests to the helper, read-only
	stCodeVA  = 0x7FFF_FFFF_E000 // the code page (also the stub's executable)
	stLimit   = stAltVA
)

// The shared memory (a memfd): the alternate stack, the control page and
// the request page.
const (
	stCtlOff  = stAltSize
	stReqOff  = stAltSize + sePage
	stShmSize = stAltSize + 2*sePage
)

// The control page (systrap_linux_amd64.s).
const (
	stState          = 0 // 0: running guest code, 1: trapped, 2: bacon is done
	stStubSleeping   = 4
	stBaconSleeping  = 8
	stFSBySyscall    = 12 // the handler uses arch_prctl, not RDFSBASE
	stFSBase         = 16
	stGSBase         = 24
	stUC             = 32 // the handler's ucontext and siginfo
	stInfo           = 40
	stResult         = 48 // of the helper's last system call
	stHelperSleeping = 56
	stDone           = 60   // the helper's last request
	stMsg            = 1024 // to receive a window with (mapWindow)
)

const (
	stRunning = 0
	stTrapped = 1
	stResume  = 2
)

// Descriptors of the stub (seFDCode and seFDRAM come first, seFDShared and seFDRecv last).
const (
	stFDShm  = 5
	stFDPipe = 6
)

// stSpin is how long bacon spins for the stub before it sleeps. The stub
// spins about as long for bacon (SPIN in the assembly). Waking a thread
// that sleeps on another core takes some microseconds, which is what a
// round trip would otherwise cost.
const stSpin = 30 * time.Microsecond

// stCancelGrace is how long a canceled stub may run on: only guest code
// that blocked the cancel signal (with a forged signal frame) can, and the
// stub is killed.
const stCancelGrace = 10 * time.Second

// Offsets in the signal frame: struct ucontext and struct sigcontext.
const (
	ucMcontext = 40
	ucSigmask  = 296
	scR8       = 0
	scRDI      = 64
	scRSI      = 72
	scRBP      = 80
	scRBX      = 88
	scRDX      = 96
	scRAX      = 104
	scRCX      = 112
	scRSP      = 120
	scRIP      = 128
	scEFLAGS   = 136
	scErr      = 152
	scTrapno   = 160
	scFpstate  = 184

	fpxSwBytes = 464 // struct _fpx_sw_bytes in the FXSAVE area
	fpxMagic1  = 0x46505853
)

const sysSeccomp = 1 // si_code of a SIGSYS from seccomp

// sa_flags
const (
	saSiginfo  = 4
	saOnstack  = 0x08000000
	saRestorer = 0x04000000
)

func stCode()
func stCodePC() unsafe.Pointer

// stEntry finds the entry points of stCode by their markers.
var stEntry = sync.OnceValues(func() (stLayout, error) {
	code := unsafe.Slice((*byte)(stCodePC()), 4096)
	var l stLayout
	marks := map[uint32]*int{0xBAC00001: &l.tramp, 0xBAC00002: &l.init, 0xBAC00003: &l.restorer, 0xBAC00004: &l.handler, 0xBAC00005: &l.helper, 0xBAC00006: &l.start, 0xBAC00007: &l.high}
	for i := 0; i+8 <= len(code); i++ {
		if code[i] != 0x0F || code[i+1] != 0x1F || code[i+2] != 0x84 || code[i+3] != 0 {
			continue
		}
		id := binary.LittleEndian.Uint32(code[i+4:])
		if id == 0xBAC0FFFF {
			l.code = code[:i]
			break
		}
		if p, ok := marks[id]; ok {
			*p = i + 8
			delete(marks, id)
		}
	}
	if l.code == nil || len(marks) != 0 {
		return l, errors.New("vm: the systrap stub's code is not as expected")
	}
	return l, nil
})

type stLayout struct {
	code []byte
	// Entry points: start is the executable's, which goes on at high in
	// the code page; tramp is a system call instruction.
	start, high, tramp, init, restorer, handler, helper int
}

// The stub's executable: one page, at seELFBase and at stCodeVA.
const (
	stCodeOff  = 0x200 // the code
	stDataOff  = 0xA00
	stSSOff    = stDataOff        // stack_t for sigaltstack
	stSAOff    = stDataOff + 0x20 // struct kernel_sigaction
	stFullOff  = stDataOff + 0x40 // a full signal mask
	stEmptyOff = stDataOff + 0x48 // an empty one
	stProgHOff = stDataOff + 0x50 // the helper's filter (struct sock_fprog)
	stProgGOff = stDataOff + 0x60 // the guest thread's
	stSigsOff  = stDataOff + 0x70 // the signals to handle, a byte each, then 0
	stInsnOff  = stDataOff + 0x80 // the filters' instructions
)

// stIP is where entry off of the code is in the code page.
func stIP(off int) uint64 { return stCodeVA + stCodeOff + uint64(off) }

// stSignals are the signals that the handler takes: those of the guest's
// exceptions, SIGSYS, and the cancel signal.
var stSignals = []unix.Signal{unix.SIGSYS, unix.SIGSEGV, unix.SIGBUS, unix.SIGILL, unix.SIGFPE, unix.SIGTRAP, seCancelSig}

func stImage(l stLayout) ([]byte, error) {
	b := make([]byte, sePage)
	le := binary.LittleEndian
	copy(b, "\x7fELF\x02\x01\x01")
	le.PutUint16(b[16:], 2) // ET_EXEC
	le.PutUint16(b[18:], seELFMachine)
	le.PutUint32(b[20:], 1)
	le.PutUint64(b[24:], seELFBase+stCodeOff+uint64(l.start))
	le.PutUint64(b[32:], 64)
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
	if stCodeOff+len(l.code) > stDataOff {
		return nil, fmt.Errorf("vm: the systrap stub's code is %d bytes", len(l.code))
	}
	copy(b[stCodeOff:], l.code)
	// The jump from the executable to the code page.
	patched := false
	for i := stCodeOff; i+8 <= stCodeOff+len(l.code); i++ {
		if le.Uint64(b[i:]) == 0x1122334455667788 {
			le.PutUint64(b[i:], stIP(l.high))
			patched = true
			break
		}
	}
	if !patched {
		return nil, errors.New("vm: the systrap stub's code has no jump to patch")
	}
	for i, sig := range stSignals {
		b[stSigsOff+i] = byte(sig)
	}

	le.PutUint64(b[stSSOff:], stAltVA)
	le.PutUint64(b[stSSOff+16:], stAltSize)
	le.PutUint64(b[stSAOff:], stIP(l.handler))
	le.PutUint64(b[stSAOff+8:], saSiginfo|saOnstack|saRestorer)
	le.PutUint64(b[stSAOff+16:], stIP(l.restorer))
	le.PutUint64(b[stSAOff+24:], ^uint64(0)) // everything blocked in the handler
	le.PutUint64(b[stFullOff:], ^uint64(0))

	off := stInsnOff
	for _, p := range []struct {
		at int
		f  []unix.SockFilter
	}{{stProgHOff, stFilter(false)}, {stProgGOff, stFilter(true)}} {
		le.PutUint16(b[p.at:], uint16(len(p.f)))
		le.PutUint64(b[p.at+8:], stCodeVA+uint64(off))
		for _, ins := range p.f {
			if off+8 > sePage {
				return nil, errors.New("vm: the systrap filters do not fit")
			}
			le.PutUint16(b[off:], ins.Code)
			b[off+2], b[off+3] = ins.Jt, ins.Jf
			le.PutUint32(b[off+4:], ins.K)
			off += 8
		}
	}
	return b, nil
}

// stFilter is the seccomp filter of the helper (guest false), which the
// guest thread also has, or the one that the guest thread adds. Either
// turns a system call from anywhere but the code page into SIGSYS. The
// helper's allows everything from the code page; the guest thread's only
// what the handler needs. (Filters stack: the stricter result wins.)
func stFilter(guest bool) []unix.SockFilter {
	ld := func(off uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: off}
	}
	jmp := func(op uint16, k uint32, jt, jf uint8) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | op | unix.BPF_K, K: k, Jt: jt, Jf: jf}
	}
	ret := func(k uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: k} }
	lo := uint32(stCodeVA & 0xFFFF_FFFF)
	// struct seccomp_data: nr at 0, arch at 4, instruction_pointer at 8.
	// The returns are last: trap, allow, kill; jumps count the
	// instructions between.
	f := []unix.SockFilter{
		ld(4), jmp(unix.BPF_JEQ, seAuditArch, 0, 0), // -> kill
		ld(12), jmp(unix.BPF_JEQ, uint32(stCodeVA>>32), 0, 0), // -> trap
		ld(8), jmp(unix.BPF_JGE, lo, 0, 0), // -> trap
		jmp(unix.BPF_JGE, lo+sePage, 0, 0), // -> trap, else on
	}
	if guest {
		f = append(f, ld(0),
			jmp(unix.BPF_JEQ, unix.SYS_FUTEX, 0, 0),           // -> allow
			jmp(unix.BPF_JEQ, unix.SYS_RT_SIGRETURN, 0, 0),    // -> allow
			jmp(unix.BPF_JEQ, unix.SYS_ARCH_PRCTL, 0, 0),      // -> allow
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JA}, // -> trap
		)
	} else {
		f = append(f, unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JA, K: 1}) // -> allow
	}
	trap, allow, kill := len(f), len(f)+1, len(f)+2
	f = append(f, ret(unix.SECCOMP_RET_TRAP), ret(unix.SECCOMP_RET_ALLOW), ret(unix.SECCOMP_RET_KILL_PROCESS))
	to := func(i, target int) uint8 { return uint8(target - i - 1) }
	f[1].Jf = to(1, kill)
	f[3].Jf = to(3, trap)
	f[5].Jf = to(5, trap)
	f[6].Jt = to(6, trap)
	if guest {
		f[8].Jt = to(8, allow)
		f[9].Jt = to(9, allow)
		f[10].Jt = to(10, allow)
		f[11].K = uint32(to(11, trap))
	}
	return f
}

// stCodeFile is the stub's executable in a read-only memfd, made once.
var stCodeFile = sync.OnceValues(func() (*os.File, error) {
	l, err := stEntry()
	if err != nil {
		return nil, err
	}
	img, err := stImage(l)
	if err != nil {
		return nil, err
	}
	fd, err := unix.MemfdCreate("bacon-systrap", unix.MFD_CLOEXEC|unix.MFD_EXEC)
	if errors.Is(err, unix.EINVAL) {
		fd, err = unix.MemfdCreate("bacon-systrap", unix.MFD_CLOEXEC)
	}
	if err != nil {
		return nil, fmt.Errorf("vm: memfd for the stub: %w", err)
	}
	rw := os.NewFile(uintptr(fd), "bacon-systrap")
	defer rw.Close()
	if _, err := rw.Write(img); err != nil {
		return nil, err
	}
	return os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
})

// stFSGSBase reports whether user mode may use RDFSBASE and its kin
// (AT_HWCAP2 has HWCAP2_FSGSBASE).
var stFSGSBase = sync.OnceValue(func() bool {
	b, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return false
	}
	for i := 0; i+16 <= len(b); i += 16 {
		if binary.LittleEndian.Uint64(b[i:]) == 26 { // AT_HWCAP2
			return binary.LittleEndian.Uint64(b[i+8:])&2 != 0
		}
	}
	return false
})

// The stubs are started by one thread that lives for ever: a stub dies with
// the thread that started it (Pdeathsig), and only that thread can set it
// up with ptrace.
type stSpawnReq struct {
	ram    *os.File
	shared seShared
	reply  chan stSpawnRes
}

type stSpawnRes struct {
	p   *stProc
	err error
}

var stSpawner = sync.OnceValue(func() chan stSpawnReq {
	ch := make(chan stSpawnReq)
	go func() {
		runtime.LockOSThread() // for ever
		for r := range ch {
			p, err := stSpawn(r.ram, r.shared)
			r.reply <- stSpawnRes{p, err}
		}
	}()
	return ch
})

func stNewProc(ram *os.File, shared seShared) (*stProc, error) {
	reply := make(chan stSpawnRes, 1)
	stSpawner() <- stSpawnReq{ram, shared, reply}
	r := <-reply
	return r.p, r.err
}

// stProc is a stub process.
type stProc struct {
	pid  int
	shm  []byte // the shared memory, as bacon maps it
	pipe int    // the read end of the helper's pipe
	seq  uint32 // the last request to the helper

	// Where the kernel puts the signal frame on the alternate stack, as
	// seen at the first trap, before any guest code ran. Bacon never
	// takes these from the stub again.
	uc, info, fp int
	fpLen        int // of the XSAVE (or FXSAVE) image at fp

	base seRegs // the registers at the start: the user segments

	space  *stSpace       // the address space it serves
	mapped map[uint64]int // page -> PROT_*; with space.mu
	dead   atomic.Bool

	res *stRes
}

// stRes is what a stub holds in bacon. It is given back only when the
// stProc is unreachable: until then a thread may be using the memory, or
// signal the process, whose number must not be reused before.
type stRes struct {
	shm  []byte
	pipe int
	pid  int
}

func (r *stRes) free() {
	if r.pid > 0 {
		unix.Kill(r.pid, unix.SIGKILL)
		var ws unix.WaitStatus
		for {
			if _, err := unix.Wait4(r.pid, &ws, unix.WALL, nil); err != unix.EINTR {
				break
			}
		}
	}
	unix.Close(r.pipe)
	unix.Munmap(r.shm)
}

// stSpawn starts a stub and sets it up through ptrace, then lets it go.
func stSpawn(ram *os.File, shared seShared) (p *stProc, err error) {
	code, err := stCodeFile()
	if err != nil {
		return nil, err
	}
	shmFD, err := unix.MemfdCreate("bacon-systrap-shm", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	shmFile := os.NewFile(uintptr(shmFD), "bacon-systrap-shm")
	defer shmFile.Close()
	if err := shmFile.Truncate(stShmSize); err != nil {
		return nil, err
	}
	shm, err := unix.Mmap(shmFD, 0, stShmSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	var pp [2]int
	if err := unix.Pipe2(pp[:], unix.O_CLOEXEC); err != nil {
		unix.Munmap(shm)
		return nil, err
	}
	p = &stProc{shm: shm, pipe: pp[0], mapped: map[uint64]int{}, res: &stRes{shm: shm, pipe: pp[0]}}
	runtime.AddCleanup(p, (*stRes).free, p.res)
	defer func() {
		if err != nil {
			p.kill()
			err = fmt.Errorf("vm: systrap stub: %w", err)
		}
	}()
	if !stFSGSBase() {
		binary.LittleEndian.PutUint32(p.ctl()[stFSBySyscall:], 1)
	}
	stuck := stWatchSpawn(unix.Gettid())
	pid, err := syscall.ForkExec(fmt.Sprintf("/proc/self/fd/%d", seFDCode), []string{"bacon-stub"}, &syscall.ProcAttr{
		Env:   []string{},
		Files: shared.files(code, ram, uintptr(shmFD), uintptr(pp[1])),
		Sys:   &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL},
	})
	close(stuck)
	unix.Close(pp[1])
	if err != nil {
		return p, err
	}
	p.pid, p.res.pid = pid, pid
	// It sets itself up (stCode) and traps.
	if err := p.waitTrap(nil); err != nil {
		return p, err
	}
	ctl := p.ctl()
	le := binary.LittleEndian
	p.uc = int(le.Uint64(ctl[stUC:]) - stAltVA)
	p.info = int(le.Uint64(ctl[stInfo:]) - stAltVA)
	alt := p.shm[:stAltSize]
	if p.uc < 0 || p.uc+ucSigmask+8 > stAltSize || p.info < 0 || p.info+128 > stAltSize {
		return p, fmt.Errorf("signal frame at %#x", le.Uint64(ctl[stUC:]))
	}
	p.fp = int(le.Uint64(alt[p.uc+ucMcontext+scFpstate:]) - stAltVA)
	p.fpLen = FxsaveSize
	if p.fp < 0 || p.fp+FxsaveSize > stAltSize {
		return p, fmt.Errorf("FP state at %#x", le.Uint64(alt[p.uc+ucMcontext+scFpstate:]))
	}
	if le.Uint32(alt[p.fp+fpxSwBytes:]) == fpxMagic1 {
		p.fpLen = int(le.Uint32(alt[p.fp+fpxSwBytes+16:]))
		if p.fpLen < XsaveSize || p.fp+p.fpLen > stAltSize {
			return p, fmt.Errorf("XSAVE image of %d bytes", p.fpLen)
		}
	}
	if sig := int32(le.Uint32(alt[p.info:])); sig != int32(unix.SIGTRAP) {
		return p, fmt.Errorf("started with signal %d", sig)
	}
	mc := alt[p.uc+ucMcontext:]
	p.base.Cs, p.base.Ss = uint64(le.Uint16(mc[144:])), uint64(le.Uint16(mc[150:]))
	return p, nil
}

func (p *stProc) ctl() []byte { return p.shm[stCtlOff : stCtlOff+sePage] }
func (p *stProc) req() []byte { return p.shm[stReqOff : stReqOff+sePage] }

func (p *stProc) word(b []byte, off int) *uint32 { return (*uint32)(unsafe.Pointer(&b[off])) }

// kill ends the stub. Its mappings go with it. It is reaped later
// (stRes).
func (p *stProc) kill() {
	if !p.dead.Swap(true) && p.pid > 0 {
		unix.Kill(p.pid, unix.SIGKILL)
	}
}

// exited reports whether the stub has ended (without reaping it).
func (p *stProc) exited() bool {
	var si unix.Siginfo
	err := unix.Waitid(unix.P_PID, p.pid, &si, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
	return err != nil || si.Signo != 0
}

func futexWake(addr *uint32) {
	unix.RawSyscall6(unix.SYS_FUTEX, uintptr(unsafe.Pointer(addr)), 1 /* FUTEX_WAKE */, 1, 0, 0, 0)
}

func futexWait(addr *uint32, val uint32, d time.Duration) {
	ts := unix.NsecToTimespec(d.Nanoseconds())
	unix.Syscall6(unix.SYS_FUTEX, uintptr(unsafe.Pointer(addr)), 0 /* FUTEX_WAIT */, uintptr(val), uintptr(unsafe.Pointer(&ts)), 0, 0)
}

// waitTrap waits until the stub says it trapped. cancel, if not nil, is
// when a cancel was asked for (0: not).
func (p *stProc) waitTrap(cancel *atomic.Int64) error {
	ctl := p.ctl()
	state, sleeping := p.word(ctl, stState), p.word(ctl, stBaconSleeping)
	start := time.Now()
	for i := 0; ; i++ {
		if atomic.LoadUint32(state) == stTrapped {
			return nil
		}
		if i&63 == 63 && time.Since(start) > stSpin {
			break
		}
	}
	for {
		atomic.StoreUint32(sleeping, 1)
		s := atomic.LoadUint32(state)
		if s != stTrapped {
			futexWait(state, s, 100*time.Millisecond)
		}
		atomic.StoreUint32(sleeping, 0)
		if atomic.LoadUint32(state) == stTrapped {
			return nil
		}
		if p.exited() {
			p.kill()
			return fmt.Errorf("vm: stub %d ended (seccomp: it ran a system call it may not)", p.pid)
		}
		if cancel != nil {
			if c := cancel.Load(); c != 0 && time.Since(time.Unix(0, c)) > stCancelGrace {
				p.kill()
				return fmt.Errorf("vm: stub %d ignored a cancel", p.pid)
			}
		}
	}
}

// resume lets the stub return from its handler.
func (p *stProc) resume() {
	ctl := p.ctl()
	atomic.StoreUint32(p.word(ctl, stState), stResume)
	if atomic.LoadUint32(p.word(ctl, stStubSleeping)) != 0 {
		futexWake(p.word(ctl, stState))
	}
}

// sys makes the helper execute a system call and waits until it has. The
// result is only what the stub's memory says. With space.mu held, or
// before the stub is anyone's.
func (p *stProc) sys(nr uint64, args ...uint64) (uint64, error) {
	if p.dead.Load() {
		return 0, fmt.Errorf("vm: stub %d is dead", p.pid)
	}
	req, ctl, le := p.req(), p.ctl(), binary.LittleEndian
	le.PutUint64(req[8:], nr)
	var a [6]uint64
	copy(a[:], args)
	for i, v := range a {
		le.PutUint64(req[16+8*i:], v)
	}
	p.seq++
	atomic.StoreUint32(p.word(req, 0), p.seq)
	if atomic.LoadUint32(p.word(ctl, stHelperSleeping)) != 0 {
		futexWake(p.word(req, 0))
	}
	start := time.Now()
	for i := 0; atomic.LoadUint32(p.word(ctl, stDone)) != p.seq; i++ {
		if i&63 == 63 && time.Since(start) > stSpin {
			break
		}
	}
	// Only the byte in the pipe says that it is done.
	var b [1]byte
	for {
		n, err := unix.Read(p.pipe, b[:])
		if n == 1 {
			break
		}
		if err == unix.EINTR {
			continue
		}
		if n == 0 || err != nil {
			p.kill()
			return 0, fmt.Errorf("vm: stub %d: helper: %v", p.pid, err)
		}
	}
	r := le.Uint64(ctl[stResult:])
	if int64(r) < 0 && int64(r) > -4096 {
		return r, unix.Errno(-int64(r))
	}
	return r, nil
}

// message implements windowStub (sewindow_linux.go). The message is in the
// control page: the guest's code can change it, see mapWindow.
func (p *stProc) message(size int, msg func(addr uint64) []byte) (uint64, func() error, error) {
	const addr = stCtlVA + stMsg
	copy(p.ctl()[stMsg:stMsg+size], msg(addr))
	return addr, func() error { return nil }, nil
}

// unmap removes the guest's pages in [start, end). With space.mu held.
func (p *stProc) unmap(start, end uint64) error {
	end = min(end, stLimit)
	if start >= end || len(p.mapped) == 0 {
		return nil
	}
	var pages []uint64
	if (end-start)/pageSize < uint64(len(p.mapped)) {
		for va := start &^ pageMask; va < end; va += pageSize {
			if _, ok := p.mapped[va]; ok {
				pages = append(pages, va)
			}
		}
	} else {
		for va := range p.mapped {
			if va >= start && va < end {
				pages = append(pages, va)
			}
		}
	}
	if len(pages) == 0 {
		return nil
	}
	if _, err := p.sys(unix.SYS_MUNMAP, start, end-start); err != nil {
		return fmt.Errorf("vm: stub unmap: %w", err)
	}
	for _, va := range pages {
		delete(p.mapped, va)
	}
	return nil
}

// stSpace is the stubs of one address space.
type stSpace struct {
	key     any
	mu      sync.Mutex
	procs   []*stProc // all of them, in use or not
	free    []*stProc
	watched bool // its mappings are removed as they change
	dead    bool
}

// invalidate removes [start, end) from every stub of the space, whether it
// runs or not (mm.AddressSpace.Watch).
func (sp *stSpace) invalidate(start, end uint64) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for _, p := range sp.procs {
		if err := p.unmap(start, end); err != nil {
			// A stub that cannot be made to forget a page must not
			// run again.
			p.kill()
		}
	}
}

// stMachine is the part of a seMachine for systrap.
type stMachine struct {
	mu      sync.Mutex
	spaces  map[any]*stSpace
	pool    []*stProc // fresh stubs
	filling bool      // a goroutine fills the pool
	closed  bool
	fp      []byte // an FP image in its initial state, from the first stub
	base    seRegs
}

// stPoolSize is how many fresh stubs a machine keeps. Every new address
// space (fork, exec) takes one, and starting one takes about half a
// millisecond.
const stPoolSize = 4

// stVP is the part of a VP's seStub for systrap: what it runs in now, and
// its FP registers while they are not in a stub's frame.
type stVP struct {
	proc    atomic.Pointer[stProc]
	fp      []byte
	fpBuf   bool // fp holds the registers (not the frame)
	fpDirty bool // fp must be put into the frame
	cancel  atomic.Int64
}

func newST(sm *seMachine) error {
	p, err := stNewProc(sm.ram, sm.shared)
	if err != nil {
		return err
	}
	st := &stMachine{spaces: map[any]*stSpace{}, base: p.base}
	st.fp = append([]byte(nil), p.shm[p.fp:p.fp+p.fpLen]...)
	st.pool = append(st.pool, p)
	sm.st = st
	return nil
}

func (st *stMachine) close() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	for _, p := range st.pool {
		p.kill()
	}
	st.pool = nil
	for _, sp := range st.spaces {
		sp.mu.Lock()
		for _, p := range sp.procs {
			p.kill()
		}
		sp.dead = true
		sp.mu.Unlock()
	}
	st.spaces = nil
}

// space returns the stubs of the address space that v runs.
func (sm *seMachine) space(v *VCPU) *stSpace {
	var key any = v.wantRoot
	if v.TLB != nil {
		key = v.TLB
	}
	st := sm.st
	st.mu.Lock()
	defer st.mu.Unlock()
	if sp := st.spaces[key]; sp != nil {
		return sp
	}
	sp := &stSpace{key: key}
	if w, ok := v.TLB.(interface {
		Watch(func(start, end uint64), func()) bool
	}); ok {
		sp.watched = w.Watch(sp.invalidate, func() { sm.release(sp) })
	}
	st.spaces[key] = sp
	return sp
}

// release kills the stubs of an address space that is gone.
func (sm *seMachine) release(sp *stSpace) {
	st := sm.st
	st.mu.Lock()
	if st.spaces[sp.key] == sp {
		delete(st.spaces, sp.key)
	}
	st.mu.Unlock()
	sp.mu.Lock()
	sp.dead = true
	procs := sp.procs
	sp.procs, sp.free = nil, nil
	sp.mu.Unlock()
	for _, p := range procs {
		p.kill()
	}
}

// fresh returns a stub that has not run guest code.
func (sm *seMachine) fresh() (*stProc, error) {
	st := sm.st
	st.mu.Lock()
	var p *stProc
	if n := len(st.pool); n > 0 {
		p, st.pool = st.pool[n-1], st.pool[:n-1]
	}
	fill := !st.filling && !st.closed
	st.filling = st.filling || fill
	st.mu.Unlock()
	if fill {
		go sm.fill()
	}
	if p != nil {
		return p, nil
	}
	return stNewProc(sm.ram, sm.shared)
}

// fill starts stubs until the pool is full.
func (sm *seMachine) fill() {
	st := sm.st
	for {
		st.mu.Lock()
		if st.closed || len(st.pool) >= stPoolSize {
			st.filling = false
			st.mu.Unlock()
			return
		}
		st.mu.Unlock()
		p, err := stNewProc(sm.ram, sm.shared)
		st.mu.Lock()
		if err != nil || st.closed {
			st.filling = false
			st.mu.Unlock()
			if p != nil {
				p.kill()
			}
			return
		}
		st.pool = append(st.pool, p)
		st.mu.Unlock()
	}
}

// stAcquire makes v run in a stub of its address space.
func (v *VCPU) stAcquire() (*stProc, error) {
	s := v.stub
	vp := s.sys
	cur := vp.proc.Load()
	sm := v.m.se
	sp := sm.space(v)
	if cur != nil && cur.space == sp && !cur.dead.Load() {
		return cur, nil
	}
	if cur != nil {
		v.stLeave(cur)
	}
	sp.mu.Lock()
	var p *stProc
	for len(sp.free) > 0 && p == nil {
		n := len(sp.free)
		p, sp.free = sp.free[n-1], sp.free[:n-1]
		if p.dead.Load() {
			p = nil
		}
	}
	sp.mu.Unlock()
	if p == nil {
		var err error
		if p, err = sm.fresh(); err != nil {
			return nil, err
		}
		sp.mu.Lock()
		if sp.dead {
			sp.mu.Unlock()
			p.kill()
			return nil, errors.New("vm: the address space is gone")
		}
		p.space = sp
		sp.procs = append(sp.procs, p)
		sp.mu.Unlock()
	}
	vp.proc.Store(p)
	// The registers go into the new frame.
	s.dirty = true
	if vp.fpBuf {
		vp.fpDirty = true
	}
	return p, nil
}

// stLeave takes v out of stub p, which goes back to its space.
func (v *VCPU) stLeave(p *stProc) {
	vp := v.stub.sys
	if !vp.fpBuf && !p.dead.Load() {
		vp.fp = append(vp.fp[:0], p.shm[p.fp:p.fp+p.fpLen]...)
		vp.fpBuf = true
	}
	vp.proc.Store(nil)
	sp := p.space
	sp.mu.Lock()
	if !sp.dead && !p.dead.Load() {
		sp.free = append(sp.free, p)
	}
	sp.mu.Unlock()
}

func (sm *seMachine) stBind(idx uint32) *seStub {
	runtime.LockOSThread()
	sm.mu.Lock()
	s := sm.ctx[idx]
	if s == nil {
		s = &seStub{sys: &stVP{}}
		sm.ctx[idx] = s
	}
	sm.mu.Unlock()
	s.canceled = false
	return s
}

func (sm *seMachine) stUnbind(v *VCPU) {
	if p := v.stub.sys.proc.Load(); p != nil {
		v.stLeave(p)
	}
	runtime.UnlockOSThread()
}

func (sm *seMachine) stCancel(idx uint32) {
	sm.mu.Lock()
	s := sm.ctx[idx]
	sm.mu.Unlock()
	if s == nil {
		return
	}
	s.sys.cancel.CompareAndSwap(0, time.Now().UnixNano())
	if p := s.sys.proc.Load(); p != nil && !p.dead.Load() {
		unix.Tgkill(p.pid, p.pid, seCancelSig)
	}
}

// stRun runs v's guest code until a system call or an exception that bacon
// handles. Faults of pages that the page tables allow are handled here.
func (v *VCPU) stRun(flush bool) (seStop, error) {
	s := v.stub
	vp := s.sys
	p, err := v.stAcquire()
	if err != nil {
		return seStop{}, err
	}
	if vp.cancel.Swap(0) != 0 {
		return seStop{}, ErrCanceled
	}
	sp := p.space
	if flush && !sp.watched {
		sp.mu.Lock()
		err := v.stFlush(p)
		sp.mu.Unlock()
		if err != nil {
			return seStop{}, err
		}
	}
	s.gen = v.FlushGen
	for {
		v.stPut(p)
		p.resume()
		if err := p.waitTrap(&vp.cancel); err != nil {
			return seStop{}, err
		}
		st, err, again := v.stTrap(p)
		if err != nil || !again {
			return st, err
		}
	}
}

// stFlush brings the mappings of a stub whose space is not watched up to
// date, as seFlush does. With space.mu held.
func (v *VCPU) stFlush(p *stProc) error {
	var ranges [][2]uint64
	ok := v.TLB != nil && v.TLB.Invalidated(v.stub.gen, func(start, end uint64) {
		ranges = append(ranges, [2]uint64{start, end})
	})
	if !ok || len(ranges) > seFlushRanges {
		return p.unmap(0, stLimit)
	}
	for _, r := range ranges {
		if err := p.unmap(r[0], r[1]); err != nil {
			return err
		}
	}
	return nil
}

// stPut writes what changed of v's registers into the stub's frame.
func (v *VCPU) stPut(p *stProc) {
	s, vp := v.stub, v.stub.sys
	alt := p.shm[:stAltSize]
	le := binary.LittleEndian
	if s.dirty {
		g := &s.regs
		mc := alt[p.uc+ucMcontext:]
		for i, r := range []uint64{g.R8, g.R9, g.R10, g.R11, g.R12, g.R13, g.R14, g.R15, g.Rdi, g.Rsi, g.Rbp, g.Rbx, g.Rdx, g.Rax, g.Rcx, g.Rsp, g.Rip, g.Eflags} {
			le.PutUint64(mc[scR8+8*i:], r)
		}
		s.dirty = false
	}
	ctl := p.ctl()
	le.PutUint64(ctl[stFSBase:], s.regs.Fs_base)
	le.PutUint64(ctl[stGSBase:], s.regs.Gs_base)
	// The guest's signal mask is bacon's; the stub's stays empty.
	le.PutUint64(alt[p.uc+ucSigmask:], 0)
	if vp.fpDirty {
		copy(alt[p.fp:p.fp+p.fpLen], vp.fp)
		vp.fpDirty = false
	}
}

// stTrap reads what the stub trapped for. again: it was a fault that is
// fixed, the guest goes on.
func (v *VCPU) stTrap(p *stProc) (st seStop, err error, again bool) {
	s, vp := v.stub, v.stub.sys
	alt := p.shm[:stAltSize]
	ctl := p.ctl()
	le := binary.LittleEndian
	mc := alt[p.uc+ucMcontext:]
	g := &s.regs
	for i, r := range []*uint64{&g.R8, &g.R9, &g.R10, &g.R11, &g.R12, &g.R13, &g.R14, &g.R15, &g.Rdi, &g.Rsi, &g.Rbp, &g.Rbx, &g.Rdx, &g.Rax, &g.Rcx, &g.Rsp, &g.Rip, &g.Eflags} {
		*r = le.Uint64(mc[scR8+8*i:])
	}
	g.Fs_base, g.Gs_base = le.Uint64(ctl[stFSBase:]), le.Uint64(ctl[stGSBase:])
	g.Orig_rax = g.Rax // seccomp has rolled the system call back
	vp.fpBuf = false   // the frame holds them now
	info := alt[p.info:]
	sig := unix.Signal(le.Uint32(info[0:]))
	st = seStop{sig: sig, code: int32(le.Uint32(info[8:])), addr: le.Uint64(info[16:])}
	switch sig {
	case unix.SIGSYS:
		return seStop{syscall: true}, nil, false
	case seCancelSig:
		vp.cancel.Store(0)
		return st, ErrCanceled, false
	case unix.SIGSEGV:
		if st.code == segvMapErr || st.code == segvAccErr {
			fixed, err := v.stFault(p, &st, le.Uint64(mc[scErr:]))
			if err != nil {
				return st, err, false
			}
			if fixed {
				if vp.cancel.Swap(0) != 0 {
					return st, ErrCanceled, false
				}
				return st, nil, true
			}
		}
		if st.code == siKernel && v.m.se.cpuid && v.stCPUID(p) {
			if vp.cancel.Swap(0) != 0 {
				return st, ErrCanceled, false
			}
			return st, nil, true
		}
	case unix.SIGBUS, unix.SIGILL, unix.SIGFPE, unix.SIGTRAP:
	default:
		return st, nil, true // not the guest's
	}
	return st, nil, false
}

// stCPUID answers a CPUID that faulted (cpuid_linux_amd64.go) and steps
// over it. A general protection fault that is not at a CPUID goes to the
// guest as it is.
func (v *VCPU) stCPUID(p *stProc) bool {
	g := &v.stub.regs
	sp := p.space
	sp.mu.Lock()
	ok := insnAt(v.m.Mem, v.wantRoot, g.Rip, 0x0F, 0xA2)
	sp.mu.Unlock()
	if !ok {
		return false
	}
	a, b, c, d := guestCPUID(uint32(g.Rax), uint32(g.Rcx), v.m.avx)
	g.Rax, g.Rbx, g.Rcx, g.Rdx = uint64(a), uint64(b), uint64(c), uint64(d)
	g.Rip += 2
	v.stub.dirty = true
	return true
}

// stFault maps the page of a fault if the page tables allow the access. The
// error code of the fault says what it was.
func (v *VCPU) stFault(p *stProc, st *seStop, errcode uint64) (bool, error) {
	st.write = errcode&2 != 0
	st.exec = errcode&0x10 != 0
	page := st.addr &^ pageMask
	if page >= stLimit {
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
	sp := p.space
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if p.dead.Load() {
		return false, fmt.Errorf("vm: stub %d is dead", p.pid)
	}
	pa, have := seLookup(v.m.Mem, v.wantRoot, page)
	st.present = have != 0
	if have&need == 0 {
		return false, nil
	}
	if prot, ok := p.mapped[page]; ok && prot == have && errcode&1 != 0 {
		// Mapped as the page tables say, and still it faulted.
		st.odd = true
		return false, nil
	}
	return true, v.stMap(p, page, pa, have)
}

// stMap maps page at pa, and the pages around it that the page tables map
// with the same rights to the pages next to pa (as seMap).
func (v *VCPU) stMap(p *stProc, page, pa uint64, prot int) error {
	mem, root := v.m.Mem, v.wantRoot
	fd, base, end, fileOff, ok := v.m.se.shared.region(mem, pa)
	if !ok {
		return fmt.Errorf("vm: guest page %#x is at PA %#x, outside RAM (not supported without KVM)", page, pa)
	}
	same := func(va, want uint64) bool {
		if _, ok := p.mapped[va]; ok || va >= stLimit {
			return false
		}
		q, r := seLookup(mem, root, va)
		return r == prot && q == want
	}
	lo, hi := page, page+pageSize
	around := seMapAround
	if fd == seFDWindow {
		around = seWindowAround
	}
	for n := 0; n < around && lo >= pageSize && pa-(page-lo) > base && same(lo-pageSize, pa-(page-lo)-pageSize); n++ {
		lo -= pageSize
	}
	for n := 0; n < around && pa+(hi-page) < end && same(hi, pa+(hi-page)); n++ {
		hi += pageSize
	}
	if fd == seFDWindow {
		if err := v.m.se.shared.mapWindow(p, mem, lo, hi, pa-(page-lo), uint64(prot)); err != nil {
			p.kill() // it may have more than it should, or not know what it has
			return fmt.Errorf("vm: map host memory at guest page %#x: %w", page, err)
		}
	} else if _, err := p.sys(unix.SYS_MMAP, lo, hi-lo, uint64(prot), unix.MAP_SHARED|unix.MAP_FIXED, fd, pa-(page-lo)-base+fileOff); err != nil {
		return fmt.Errorf("vm: map guest page %#x: %w", page, err)
	}
	for va := lo; va < hi; va += pageSize {
		p.mapped[va] = prot
	}
	return nil
}

// stFPImage returns v's FP registers in the frame's format, for reading.
func (v *VCPU) stFPImage() []byte {
	vp := v.stub.sys
	if vp.fpBuf {
		return vp.fp
	}
	if p := vp.proc.Load(); p != nil && !p.dead.Load() {
		return p.shm[p.fp : p.fp+p.fpLen]
	}
	return v.m.se.st.fp
}

func (v *VCPU) stGetFP(r *Regs) error {
	b := v.stFPImage()
	if v.m.avx && len(b) >= XsaveSize {
		r.GetXsave(b)
		return nil
	}
	r.GetFxsave(b)
	r.YMMH = [16][2]uint64{}
	return nil
}

func (v *VCPU) stSetFP(r *Regs) error {
	vp := v.stub.sys
	if !vp.fpBuf {
		vp.fp = append(vp.fp[:0], v.stFPImage()...)
		vp.fpBuf = true
	}
	b := vp.fp
	if !v.m.avx || len(b) < XsaveSize {
		r.PutFxsave(b)
	} else {
		// The software-reserved bytes tell the kernel what the frame
		// holds, and what Regs does not hold stays as it was.
		var sw [512 - fpxSwBytes]byte
		copy(sw[:], b[fpxSwBytes:512])
		other := binary.LittleEndian.Uint64(b[xstateBV:]) &^ xcr0AVX
		r.PutXsave(b)
		copy(b[fpxSwBytes:512], sw[:])
		binary.LittleEndian.PutUint64(b[xstateBV:], binary.LittleEndian.Uint64(b[xstateBV:])|other)
	}
	vp.fpDirty = true
	return nil
}

// stSpawnStuck is how long a stub may take to start before bacon says what
// keeps it: ForkExec waits for the child to exec (its error pipe to close),
// which has been seen not to happen on CI's runners, for ever.
const stSpawnStuck = 20 * time.Second

// stWatchSpawn tells, on standard error, what the children of the thread tid
// are doing if the channel it returns is not closed in stSpawnStuck: their
// state, signals, the kernel's wait channel and system call, and their
// descriptors.
func stWatchSpawn(tid int) chan struct{} {
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
			return
		case <-time.After(stSpawnStuck):
		}
		b, _ := os.ReadFile(fmt.Sprintf("/proc/self/task/%d/children", tid))
		fmt.Fprintf(os.Stderr, "vm: systrap: a stub has not started in %v; children of thread %d: %q\n", stSpawnStuck, tid, b)
		var pids []int
		for _, f := range strings.Fields(string(b)) {
			if n, err := strconv.Atoi(f); err == nil {
				pids = append(pids, n)
			}
		}
		for _, pid := range pids {
			dir := fmt.Sprintf("/proc/%d/", pid)
			for _, name := range []string{"status", "wchan", "syscall", "stat", "stack"} {
				b, err := os.ReadFile(dir + name)
				fmt.Fprintf(os.Stderr, "vm: systrap: child %d %s: %q %v\n", pid, name, b, err)
			}
			ents, _ := os.ReadDir(dir + "fd")
			for _, e := range ents {
				t, _ := os.Readlink(dir + "fd/" + e.Name())
				fmt.Fprintf(os.Stderr, "vm: systrap: child %d fd %s -> %s\n", pid, e.Name(), t)
			}
		}
	}()
	return done
}
