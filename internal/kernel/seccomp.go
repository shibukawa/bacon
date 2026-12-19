package kernel

import (
	"encoding/binary"
	"fmt"
	"strings"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vm"
)

// seccomp(2): a thread's system calls go through filters, classic BPF
// programs over struct seccomp_data, before they run. Filters stack (all
// run, the most restrictive answer wins), are inherited by threads and
// children and kept across execve. Installing one needs no_new_privs or
// CAP_SYS_ADMIN.
//
// Threads without filters pay one atomic load per system call. A thread
// with a filter does not use the fast path of system calls (vm.Fast, see
// setFast), which would answer getpid and the like in the guest; calls
// through the vDSO (clock_gettime, gettimeofday, getcpu) never were system
// calls, as on Linux. SECCOMP_RET_USER_NOTIF has no listener here
// (SECCOMP_FILTER_FLAG_NEW_LISTENER is refused) and so fails the call with
// ENOSYS, as on Linux without one; SECCOMP_RET_TRACE has no tracer and does
// the same.

const (
	SECCOMP_MODE_DISABLED = 0
	SECCOMP_MODE_STRICT   = 1
	SECCOMP_MODE_FILTER   = 2

	SECCOMP_SET_MODE_STRICT  = 0
	SECCOMP_SET_MODE_FILTER  = 1
	SECCOMP_GET_ACTION_AVAIL = 2
	SECCOMP_GET_NOTIF_SIZES  = 3

	SECCOMP_FILTER_FLAG_TSYNC              = 1 << 0
	SECCOMP_FILTER_FLAG_LOG                = 1 << 1
	SECCOMP_FILTER_FLAG_SPEC_ALLOW         = 1 << 2
	SECCOMP_FILTER_FLAG_NEW_LISTENER       = 1 << 3
	SECCOMP_FILTER_FLAG_TSYNC_ESRCH        = 1 << 4
	SECCOMP_FILTER_FLAG_WAIT_KILLABLE_RECV = 1 << 5

	SECCOMP_RET_KILL_PROCESS = 0x80000000
	SECCOMP_RET_KILL_THREAD  = 0x00000000
	SECCOMP_RET_TRAP         = 0x00030000
	SECCOMP_RET_ERRNO        = 0x00050000
	SECCOMP_RET_USER_NOTIF   = 0x7fc00000
	SECCOMP_RET_TRACE        = 0x7ff00000
	SECCOMP_RET_LOG          = 0x7ffc0000
	SECCOMP_RET_ALLOW        = 0x7fff0000

	SECCOMP_RET_ACTION_FULL = 0xffff0000
	SECCOMP_RET_DATA        = 0x0000ffff

	SYS_SECCOMP_CODE = 1 // si_code of SIGSYS

	bpfMaxInsns       = 4096
	seccompMaxPath    = 32768 // MAX_INSNS_PER_PATH: of all the stacked filters, 4 more each
	seccompDataSize   = 64
	bpfMemWords       = 16
	seccompMaxErrno   = 4095
	seccompFlagsKnown = SECCOMP_FILTER_FLAG_TSYNC | SECCOMP_FILTER_FLAG_LOG | SECCOMP_FILTER_FLAG_SPEC_ALLOW |
		SECCOMP_FILTER_FLAG_NEW_LISTENER | SECCOMP_FILTER_FLAG_TSYNC_ESRCH | SECCOMP_FILTER_FLAG_WAIT_KILLABLE_RECV
)

// bpfInsn is a struct sock_filter.
type bpfInsn struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

// seccompFilter is one installed program, on top of prev. Filters never
// change: threads share them.
type seccompFilter struct {
	prog []bpfInsn
	prev *seccompFilter
	log  bool // SECCOMP_FILTER_FLAG_LOG
}

// seccompState is what a thread is under. Never changed once published.
type seccompState struct {
	mode   int
	filter *seccompFilter // SECCOMP_MODE_FILTER
}

func (s *seccompState) count() int {
	n := 0
	for f := s.filter; f != nil; f = f.prev {
		n++
	}
	return n
}

// Classic BPF.
const (
	bpfLD   = 0x00
	bpfLDX  = 0x01
	bpfST   = 0x02
	bpfSTX  = 0x03
	bpfALU  = 0x04
	bpfJMP  = 0x05
	bpfRET  = 0x06
	bpfMISC = 0x07

	bpfW   = 0x00
	bpfIMM = 0x00
	bpfABS = 0x20
	bpfMEM = 0x60
	bpfLEN = 0x80

	bpfADD = 0x00
	bpfSUB = 0x10
	bpfMUL = 0x20
	bpfDIV = 0x30
	bpfOR  = 0x40
	bpfAND = 0x50
	bpfLSH = 0x60
	bpfRSH = 0x70
	bpfNEG = 0x80
	bpfXOR = 0xa0

	bpfJA   = 0x00
	bpfJEQ  = 0x10
	bpfJGT  = 0x20
	bpfJGE  = 0x30
	bpfJSET = 0x40

	bpfK = 0x00
	bpfX = 0x08
	bpfA = 0x10 // BPF_RET | BPF_A

	bpfTAX = 0x00
	bpfTXA = 0x80
)

// seccompCheckProg is bpf_check_classic and seccomp_check_filter: the
// instructions that seccomp allows, jumps that land in the program, no
// division by a constant 0, scratch memory written before it is read, a
// return at the end.
func seccompCheckProg(prog []bpfInsn) error {
	n := len(prog)
	if n == 0 || n > bpfMaxInsns {
		return EINVAL
	}
	for pc, in := range prog {
		switch in.code {
		case bpfLD | bpfW | bpfABS:
			if in.k >= seccompDataSize || in.k&3 != 0 {
				return EINVAL
			}
		case bpfLD | bpfW | bpfLEN, bpfLDX | bpfW | bpfLEN,
			bpfRET | bpfK, bpfRET | bpfA,
			bpfALU | bpfADD | bpfK, bpfALU | bpfADD | bpfX,
			bpfALU | bpfSUB | bpfK, bpfALU | bpfSUB | bpfX,
			bpfALU | bpfMUL | bpfK, bpfALU | bpfMUL | bpfX,
			bpfALU | bpfDIV | bpfX,
			bpfALU | bpfAND | bpfK, bpfALU | bpfAND | bpfX,
			bpfALU | bpfOR | bpfK, bpfALU | bpfOR | bpfX,
			bpfALU | bpfXOR | bpfK, bpfALU | bpfXOR | bpfX,
			bpfALU | bpfLSH | bpfX, bpfALU | bpfRSH | bpfX,
			bpfALU | bpfNEG,
			bpfLD | bpfIMM, bpfLDX | bpfIMM,
			bpfMISC | bpfTAX, bpfMISC | bpfTXA:
		case bpfALU | bpfDIV | bpfK:
			if in.k == 0 {
				return EINVAL
			}
		case bpfALU | bpfLSH | bpfK, bpfALU | bpfRSH | bpfK:
			if in.k >= 32 {
				return EINVAL
			}
		case bpfLD | bpfMEM, bpfLDX | bpfMEM, bpfST, bpfSTX:
			if in.k >= bpfMemWords {
				return EINVAL
			}
		case bpfJMP | bpfJA:
			if in.k >= uint32(n-pc-1) {
				return EINVAL
			}
		case bpfJMP | bpfJEQ | bpfK, bpfJMP | bpfJEQ | bpfX,
			bpfJMP | bpfJGE | bpfK, bpfJMP | bpfJGE | bpfX,
			bpfJMP | bpfJGT | bpfK, bpfJMP | bpfJGT | bpfX,
			bpfJMP | bpfJSET | bpfK, bpfJMP | bpfJSET | bpfX:
			if pc+int(in.jt)+1 >= n || pc+int(in.jf)+1 >= n {
				return EINVAL
			}
		default:
			return EINVAL
		}
	}
	if c := prog[n-1].code; c != bpfRET|bpfK && c != bpfRET|bpfA {
		return EINVAL
	}
	// check_load_and_stores: a bit per scratch word, set once stored, on
	// every path (jumps only go forward).
	masks := make([]uint16, n)
	for i := range masks {
		masks[i] = 0xffff
	}
	var valid uint16
	for pc, in := range prog {
		valid &= masks[pc]
		switch in.code {
		case bpfST, bpfSTX:
			valid |= 1 << in.k
		case bpfLD | bpfMEM, bpfLDX | bpfMEM:
			if valid&(1<<in.k) == 0 {
				return EINVAL
			}
		case bpfJMP | bpfJA:
			masks[pc+1+int(in.k)] &= valid
			valid = 0xffff
		case bpfJMP | bpfJEQ | bpfK, bpfJMP | bpfJEQ | bpfX,
			bpfJMP | bpfJGE | bpfK, bpfJMP | bpfJGE | bpfX,
			bpfJMP | bpfJGT | bpfK, bpfJMP | bpfJGT | bpfX,
			bpfJMP | bpfJSET | bpfK, bpfJMP | bpfJSET | bpfX:
			masks[pc+1+int(in.jt)] &= valid
			masks[pc+1+int(in.jf)] &= valid
			valid = 0xffff
		}
	}
	return nil
}

// run evaluates the program on data, struct seccomp_data as 32-bit words.
// It was checked: it ends, and stays in bounds.
func (f *seccompFilter) run(data *[seccompDataSize / 4]uint32) uint32 {
	var a, x uint32
	var mem [bpfMemWords]uint32
	prog := f.prog
	for pc := 0; pc < len(prog); pc++ {
		in := &prog[pc]
		src := in.k
		if in.code&bpfX != 0 && in.code&7 >= bpfALU && in.code&7 <= bpfJMP {
			src = x
		}
		switch in.code {
		case bpfLD | bpfW | bpfABS:
			a = data[in.k/4]
		case bpfLD | bpfW | bpfLEN:
			a = seccompDataSize
		case bpfLDX | bpfW | bpfLEN:
			x = seccompDataSize
		case bpfLD | bpfIMM:
			a = in.k
		case bpfLDX | bpfIMM:
			x = in.k
		case bpfLD | bpfMEM:
			a = mem[in.k]
		case bpfLDX | bpfMEM:
			x = mem[in.k]
		case bpfST:
			mem[in.k] = a
		case bpfSTX:
			mem[in.k] = x
		case bpfMISC | bpfTAX:
			x = a
		case bpfMISC | bpfTXA:
			a = x
		case bpfRET | bpfK:
			return in.k
		case bpfRET | bpfA:
			return a
		case bpfALU | bpfNEG:
			a = -a
		case bpfJMP | bpfJA:
			pc += int(in.k)
		default:
			switch in.code & 7 {
			case bpfALU:
				switch in.code & 0xf0 {
				case bpfADD:
					a += src
				case bpfSUB:
					a -= src
				case bpfMUL:
					a *= src
				case bpfDIV:
					if src == 0 {
						return 0 // classic BPF: the program returns 0
					}
					a /= src
				case bpfOR:
					a |= src
				case bpfAND:
					a &= src
				case bpfXOR:
					a ^= src
				case bpfLSH:
					a <<= src & 31
				case bpfRSH:
					a >>= src & 31
				}
			case bpfJMP:
				var cond bool
				switch in.code & 0xf0 {
				case bpfJEQ:
					cond = a == src
				case bpfJGT:
					cond = a > src
				case bpfJGE:
					cond = a >= src
				case bpfJSET:
					cond = a&src != 0
				}
				if cond {
					pc += int(in.jt)
				} else {
					pc += int(in.jf)
				}
			}
		}
	}
	return 0 // not reached: the last instruction returns
}

// seccompAction runs the filters of s for the system call of trap e and
// returns the action that wins.
func (t *Thread) seccompAction(s *seccompState, e *vm.Trap) uint32 {
	ret, _ := t.seccompMatch(s, e)
	return ret
}

// seccompMatch is seccompAction, and whether the filter whose action won
// asked for logging (SECCOMP_FILTER_FLAG_LOG). Of equal actions, the newest
// filter's wins, as on Linux.
func (t *Thread) seccompMatch(s *seccompState, e *vm.Trap) (uint32, bool) {
	var data [seccompDataSize / 4]uint32
	data[0] = uint32(e.Nr)
	data[1] = seccompArch
	ip := e.PC + syscallInsnLen
	data[2], data[3] = uint32(ip), uint32(ip>>32)
	for i, v := range e.Args {
		data[4+2*i], data[5+2*i] = uint32(v), uint32(v>>32)
	}
	ret, log := uint32(SECCOMP_RET_ALLOW), false
	for f := s.filter; f != nil; f = f.prev {
		if r := f.run(&data); int32(r&SECCOMP_RET_ACTION_FULL) < int32(ret&SECCOMP_RET_ACTION_FULL) {
			ret, log = r, f.log
		}
	}
	return ret, log
}

// seccompEnter decides about the system call of trap e under s. It returns
// false with the call's result if the call does not run; then the thread
// may have exited, or have a SIGSYS to take.
func (t *Thread) seccompEnter(s *seccompState, e *vm.Trap) (uint64, bool) {
	if s.mode == SECCOMP_MODE_STRICT {
		switch e.Nr {
		case SYS_READ, SYS_WRITE, SYS_EXIT, SYS_RT_SIGRETURN:
			return 0, true
		}
		t.seccompLog("strict", e, SECCOMP_RET_KILL_THREAD, true)
		t.seccompKill(SIGKILL, false)
		return 0, false
	}
	ret, log := t.seccompMatch(s, e)
	action, data := ret&SECCOMP_RET_ACTION_FULL, ret&SECCOMP_RET_DATA
	if action != SECCOMP_RET_ALLOW {
		t.seccompLog("filter", e, ret, log)
	}
	switch action {
	case SECCOMP_RET_ALLOW, SECCOMP_RET_LOG:
		return 0, true
	case SECCOMP_RET_ERRNO:
		return errno(Errno(min(data, seccompMaxErrno))), false
	case SECCOMP_RET_TRAP:
		t.forceSignal(SigInfo{
			Signo: SIGSYS, Code: SYS_SECCOMP_CODE, Errno: int32(data),
			Addr: e.PC + syscallInsnLen, Syscall: int32(e.Nr), Arch: seccompArch,
		})
		return seccompSkipped(e), false
	case SECCOMP_RET_TRACE, SECCOMP_RET_USER_NOTIF:
		// No tracer, no listener.
		return errno(ENOSYS), false
	case SECCOMP_RET_KILL_THREAD:
		t.seccompKill(SIGSYS, false)
		return 0, false
	}
	// SECCOMP_RET_KILL_PROCESS, and what is unknown.
	t.seccompKill(SIGSYS, true)
	return 0, false
}

// seccompKill ends the thread, and its process if process is set or it is
// the last thread: then the process dies of sig.
func (t *Thread) seccompKill(sig int, process bool) {
	p := t.P
	p.mu.Lock()
	alone := len(p.threads) == 1
	p.mu.Unlock()
	if process || alone {
		p.exitGroup(sig, true)
	}
	t.exitThread(0)
}

// Logging: Linux writes an action to the audit log, here the trace, by the
// rules of seccomp_log. RET_LOG and the kills are logged if
// kernel.seccomp.actions_logged has them; trap, errno, trace and
// user_notif only if also the filter that returned them was installed with
// SECCOMP_FILTER_FLAG_LOG; allow never. actions_logged is read-only here
// and can be set with docker run --sysctl.

// seccompActionNames are the names of actions in /proc/sys/kernel/seccomp.
var seccompActionNames = map[uint32]string{
	SECCOMP_RET_KILL_PROCESS: "kill_process", SECCOMP_RET_KILL_THREAD: "kill_thread",
	SECCOMP_RET_TRAP: "trap", SECCOMP_RET_ERRNO: "errno", SECCOMP_RET_USER_NOTIF: "user_notif",
	SECCOMP_RET_TRACE: "trace", SECCOMP_RET_LOG: "log", SECCOMP_RET_ALLOW: "allow",
}

const (
	// seccompActionsAvail is actions_avail: what SECCOMP_GET_ACTION_AVAIL
	// accepts (user_notif is not, there are no listeners).
	seccompActionsAvail = "kill_process kill_thread trap errno trace log allow"
	// seccompActionsLogged is the default of actions_logged.
	seccompActionsLogged = "kill_process kill_thread trap errno user_notif trace log"
)

// seccompLogged is kernel.seccomp.actions_logged.
func (k *Kernel) seccompLogged() string {
	if v, ok := k.Sysctls["kernel.seccomp.actions_logged"]; ok {
		return v
	}
	return seccompActionsLogged
}

// seccompLogs reports whether an action is logged, requested meaning that
// the filter asked for it.
func (k *Kernel) seccompLogs(ret uint32, requested bool) bool {
	action := ret & SECCOMP_RET_ACTION_FULL
	switch action {
	case SECCOMP_RET_ALLOW:
		return false
	case SECCOMP_RET_TRAP, SECCOMP_RET_ERRNO, SECCOMP_RET_TRACE, SECCOMP_RET_USER_NOTIF:
		if !requested {
			return false
		}
	case SECCOMP_RET_LOG, SECCOMP_RET_KILL_THREAD:
	default:
		action = SECCOMP_RET_KILL_PROCESS // and what is unknown
	}
	name := seccompActionNames[action]
	for _, f := range strings.Fields(k.seccompLogged()) {
		if f == name {
			return true
		}
	}
	return false
}

func (t *Thread) seccompLog(what string, e *vm.Trap, ret uint32, requested bool) {
	if tr := t.P.k.Trace; tr != nil && t.P.k.seccompLogs(ret, requested) {
		fmt.Fprintf(tr, "[%d] seccomp %s: %s(%d) -> %#x\n", t.TID, what, sysName(e.Nr), e.Nr, ret)
	}
}

// sysSeccomp is seccomp(2).
func (t *Thread) sysSeccomp(op, flags uint32, uargs uint64) uint64 {
	switch op {
	case SECCOMP_SET_MODE_STRICT:
		if flags != 0 || uargs != 0 {
			return errno(EINVAL)
		}
		return t.seccompStrict()
	case SECCOMP_SET_MODE_FILTER:
		return t.seccompFilterSet(flags, uargs)
	case SECCOMP_GET_ACTION_AVAIL:
		if flags != 0 {
			return errno(EINVAL)
		}
		var b [4]byte
		if err := t.P.MM.CopyIn(uargs, b[:]); err != nil {
			return errno(EFAULT)
		}
		switch binary.LittleEndian.Uint32(b[:]) {
		case SECCOMP_RET_KILL_PROCESS, SECCOMP_RET_KILL_THREAD, SECCOMP_RET_TRAP, SECCOMP_RET_ERRNO,
			SECCOMP_RET_TRACE, SECCOMP_RET_LOG, SECCOMP_RET_ALLOW:
			return 0
		}
		return errno(EOPNOTSUPP) // SECCOMP_RET_USER_NOTIF too: no listeners
	case SECCOMP_GET_NOTIF_SIZES:
		if flags != 0 {
			return errno(EINVAL)
		}
		var b [6]byte // struct seccomp_notif, seccomp_notif_resp, seccomp_data
		binary.LittleEndian.PutUint16(b[0:], 80)
		binary.LittleEndian.PutUint16(b[2:], 24)
		binary.LittleEndian.PutUint16(b[4:], seccompDataSize)
		return errno(t.P.MM.CopyOut(uargs, b[:]))
	}
	return errno(EINVAL)
}

func (t *Thread) seccompStrict() uint64 {
	if s := t.seccomp.Load(); s != nil && s.mode != SECCOMP_MODE_STRICT {
		return errno(EINVAL)
	}
	t.seccomp.Store(&seccompState{mode: SECCOMP_MODE_STRICT})
	return 0
}

func (t *Thread) seccompFilterSet(flags uint32, uargs uint64) uint64 {
	p := t.P
	if flags&^seccompFlagsKnown != 0 {
		return errno(EINVAL)
	}
	if flags&SECCOMP_FILTER_FLAG_NEW_LISTENER != 0 {
		p.k.Unsupported("seccomp user notification")
		return errno(EINVAL)
	}
	c := p.creds()
	if !c.noNewPrivs && !c.effective.has(capSysAdmin) {
		return errno(EACCES)
	}
	var hdr [16]byte // struct sock_fprog
	if err := p.MM.CopyIn(uargs, hdr[:]); err != nil {
		return errno(EFAULT)
	}
	n := int(binary.LittleEndian.Uint16(hdr[0:]))
	if n == 0 || n > bpfMaxInsns {
		return errno(EINVAL)
	}
	raw := make([]byte, 8*n)
	if err := p.MM.CopyIn(binary.LittleEndian.Uint64(hdr[8:]), raw); err != nil {
		return errno(EFAULT)
	}
	prog := make([]bpfInsn, n)
	for i := range prog {
		b := raw[8*i:]
		prog[i] = bpfInsn{binary.LittleEndian.Uint16(b), b[2], b[3], binary.LittleEndian.Uint32(b[4:])}
	}
	if err := seccompCheckProg(prog); err != nil {
		return errno(err)
	}
	cur := t.seccomp.Load()
	if cur != nil && cur.mode != SECCOMP_MODE_FILTER {
		return errno(EINVAL)
	}
	nf := &seccompFilter{prog: prog, log: flags&SECCOMP_FILTER_FLAG_LOG != 0}
	total := len(prog) + 4
	if cur != nil {
		nf.prev = cur.filter
		for f := cur.filter; f != nil; f = f.prev {
			total += len(f.prog) + 4
		}
	}
	if total > seccompMaxPath {
		return errno(ENOMEM)
	}
	ns := &seccompState{mode: SECCOMP_MODE_FILTER, filter: nf}
	if flags&SECCOMP_FILTER_FLAG_TSYNC == 0 {
		t.seccomp.Store(ns)
		return 0
	}
	// All the threads get it, if each is under an ancestor of the caller's
	// filter (or none). Else the call fails with the ID of one that is not.
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, o := range p.threads {
		if o == t {
			continue
		}
		os := o.seccomp.Load()
		if os == nil {
			continue
		}
		ok := os.mode == SECCOMP_MODE_FILTER
		if ok {
			ok = false
			for f := nf.prev; f != nil; f = f.prev {
				if f == os.filter {
					ok = true
					break
				}
			}
		}
		if !ok {
			if flags&SECCOMP_FILTER_FLAG_TSYNC_ESRCH != 0 {
				return errno(ESRCH)
			}
			return uint64(o.TID)
		}
	}
	for _, o := range p.threads {
		o.seccomp.Store(ns)
	}
	return 0
}

// prctlSeccomp is PR_SET_SECCOMP and PR_GET_SECCOMP.
func (t *Thread) prctlSeccomp(set bool, mode, prog uint64) uint64 {
	if !set {
		if s := t.seccomp.Load(); s != nil {
			return uint64(s.mode)
		}
		return 0
	}
	switch mode {
	case SECCOMP_MODE_STRICT:
		return t.seccompStrict()
	case SECCOMP_MODE_FILTER:
		return t.seccompFilterSet(0, prog)
	}
	return errno(EINVAL)
}

// seccompStatus is for /proc/PID/status: the mode and the number of filters.
func (t *Thread) seccompStatus() (mode, filters int) {
	if t == nil {
		return 0, 0
	}
	if s := t.seccomp.Load(); s != nil {
		return s.mode, s.count()
	}
	return 0, 0
}

// ckSeccomp is a filter in a checkpoint. Prev is the filter below it.
type ckSeccomp struct {
	Prog []uint64 // code<<48 | jt<<40 | jf<<32 | k
	Prev int
	Log  bool
}

func (s *saver) seccomp(f *seccompFilter) int {
	if f == nil {
		return 0
	}
	if id, ok := s.filters[f]; ok {
		return id
	}
	if s.filters == nil {
		s.filters = map[*seccompFilter]int{}
	}
	r := ckSeccomp{Prev: s.seccomp(f.prev), Log: f.log}
	for _, in := range f.prog {
		r.Prog = append(r.Prog, uint64(in.code)<<48|uint64(in.jt)<<40|uint64(in.jf)<<32|uint64(in.k))
	}
	s.img.Seccomp = append(s.img.Seccomp, r)
	id := len(s.img.Seccomp)
	s.filters[f] = id
	return id
}

func (l *restorer) seccomp(id int) *seccompFilter {
	if id == 0 {
		return nil
	}
	if f := l.filters[id]; f != nil {
		return f
	}
	if l.filters == nil {
		l.filters = map[int]*seccompFilter{}
	}
	r := l.img.Seccomp[id-1]
	f := &seccompFilter{prev: l.seccomp(r.Prev), log: r.Log}
	for _, v := range r.Prog {
		f.prog = append(f.prog, bpfInsn{uint16(v >> 48), uint8(v >> 40), uint8(v >> 32), uint32(v)})
	}
	if seccompCheckProg(f.prog) != nil {
		l.fail("a seccomp filter that does not check")
	}
	l.filters[id] = f
	return f
}
