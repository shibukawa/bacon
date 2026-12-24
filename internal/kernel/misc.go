package kernel

import (
	"encoding/binary"
	"math/bits"
	"reflect"
	"runtime"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
)

// System calls that are small, and those that a container may not use.

// sysProcessVM is process_vm_readv and process_vm_writev.
func (t *Thread) sysProcessVM(pid int, lvec uint64, lcnt int, rvec uint64, rcnt int, flags uint64, write bool) uint64 {
	if flags != 0 {
		return errno(EINVAL)
	}
	local, err := t.readIovec(lvec, lcnt)
	if err != nil {
		return errno(err)
	}
	remote, err := t.readIovec(rvec, rcnt)
	if err != nil {
		return errno(err)
	}
	p := t.P.k.Process(pid)
	if p == nil {
		if o := t.P.k.Thread(pid); o != nil {
			p = o.P
		} else {
			return errno(ESRCH)
		}
	}
	if !t.mayTrace(p) {
		return errno(EPERM)
	}
	mem := p.MM
	if mem == nil || mem.Released() {
		return errno(ESRCH)
	}
	total := uint64(0)
	if write {
		defer t.shootdown(mem, mem.TLBGen.Load())
	}
	buf := make([]byte, 64<<10)
	for len(local) > 0 && len(remote) > 0 {
		l, r := &local[0], &remote[0]
		if l[1] == 0 {
			local = local[1:]
			continue
		}
		if r[1] == 0 {
			remote = remote[1:]
			continue
		}
		// Up to the end of the remote page, so that what is there is copied.
		n := min(l[1], r[1], uint64(len(buf)), 4096-r[0]&4095)
		b := buf[:n]
		if write {
			if err = t.P.MM.CopyIn(l[0], b); err == nil {
				err = mem.CopyOut(r[0], b)
			}
		} else {
			if err = mem.CopyIn(r[0], b); err == nil {
				err = t.P.MM.CopyOut(l[0], b)
			}
		}
		if err != nil {
			break
		}
		l[0], l[1], r[0], r[1] = l[0]+n, l[1]-n, r[0]+n, r[1]-n
		total += n
	}
	if err != nil && total == 0 {
		return errno(EFAULT)
	}
	return total
}

// shootdown makes the threads that run in mem see that t has changed its
// mappings, if it has since TLB generation gen.
func (t *Thread) shootdown(mem *mm.AddressSpace, gen uint64) {
	if mem != t.P.MM && mem.TLBGen.Load() != gen { // of its own it takes care itself
		t.P.kickOthers(t, mem)
	}
}

// patch writes to the memory of a traced process, also where that may not.
func (t *Thread) patch(mem *mm.AddressSpace, addr uint64, b []byte) error {
	defer t.shootdown(mem, mem.TLBGen.Load())
	if err := mem.Patch(addr, b); err != nil {
		return err
	}
	// A translation of the code (translateLow) does not have the change, a
	// breakpoint for example: the program is interpreted from here on.
	if r, ok := mem.Native().(interface{ TextRange() (uint64, uint64) }); ok {
		if va, n := r.TextRange(); addr < va+n && addr+uint64(len(b)) > va {
			mem.SetNative(nil)
		}
	}
	return nil
}

// sysKcmp tells whether two processes share something.
func (t *Thread) sysKcmp(pid1, pid2, typ int, idx1, idx2 uint64) uint64 {
	k := t.P.k
	var ts [2]*Thread
	for i, id := range []int{pid1, pid2} {
		if ts[i] = k.Thread(id); ts[i] == nil {
			return errno(ESRCH)
		}
		if !t.mayTrace(ts[i].P) {
			return errno(EPERM)
		}
	}
	a, b := ts[0].P, ts[1].P
	var x, y any
	switch typ {
	case 0: // KCMP_FILE
		f, err := a.FDs.Get(int(idx1))
		if err != nil {
			return errno(err)
		}
		defer f.DecRef()
		g, err := b.FDs.Get(int(idx2))
		if err != nil {
			return errno(err)
		}
		defer g.DecRef()
		x, y = f, g
	case 1: // KCMP_VM
		x, y = a.MM, b.MM
	case 2: // KCMP_FILES
		x, y = a.FDs, b.FDs
	case 3: // KCMP_FS
		x, y = a.FS, b.FS
	case 4: // KCMP_SIGHAND
		x, y = a.Sig, b.Sig
	case 5, 6: // KCMP_IO, KCMP_SYSVSEM
		x, y = a, b
	default:
		return errno(EINVAL)
	}
	px, py := reflect.ValueOf(x).Pointer(), reflect.ValueOf(y).Pointer()
	switch {
	case px == py:
		return 0
	case px < py:
		return 1
	}
	return 2
}

// ---- scheduling ----
//
// The host schedules the threads. What programs set is kept and reported,
// and checked as on Linux; the affinity and the policies change nothing else.

const (
	schedFIFO     = 1
	schedRR       = 2
	schedDeadline = 6

	schedResetOnFork = 0x40000000
)

type sched struct {
	policy   int
	priority int
	nice     int
	affinity uint64 // 0: all
}

func allCPUs() uint64 {
	if n := runtime.NumCPU(); n < 64 {
		return 1<<uint(n) - 1
	}
	return ^uint64(0)
}

// schedOf returns the thread id (0: t) if t may look at it, or with write,
// change it.
func (t *Thread) schedOf(id int, write bool) (*Thread, error) {
	if id == 0 || id == t.TID {
		return t, nil
	}
	if id < 0 {
		return nil, EINVAL
	}
	o := t.P.k.Thread(id)
	if o == nil {
		return nil, ESRCH
	}
	if c, oc := t.P.creds(), o.P.creds(); write && c.EUID != oc.UID && c.EUID != oc.EUID && !c.effective.has(capSysNice) {
		return nil, EPERM
	}
	return o, nil
}

func (t *Thread) getSched() sched {
	t.P.mu.Lock()
	defer t.P.mu.Unlock()
	return t.sched
}

func (t *Thread) changeSched(f func(*sched)) {
	t.P.mu.Lock()
	defer t.P.mu.Unlock()
	f(&t.sched)
}

// setPolicy is what the sched_set* calls do.
func (t *Thread) setPolicy(o *Thread, policy, priority int) error {
	policy &^= schedResetOnFork
	switch policy {
	case 0, 3, 5: // OTHER, BATCH, IDLE
		if priority != 0 {
			return EINVAL
		}
	case schedFIFO, schedRR:
		if priority < 1 || priority > 99 {
			return EINVAL
		}
		if int(t.P.rlimit(14)[0]) < priority && !t.capable(capSysNice) { // RLIMIT_RTPRIO
			return EPERM
		}
	case schedDeadline:
		return EPERM
	default:
		return EINVAL
	}
	o.changeSched(func(s *sched) { s.policy, s.priority = policy, priority })
	return nil
}

func (t *Thread) setNice(o *Thread, nice int) error {
	nice = min(max(nice, -20), 19)
	if nice < o.getSched().nice && 20-nice > int(min(t.P.rlimit(13)[0], 40)) && !t.capable(capSysNice) { // RLIMIT_NICE
		return EACCES
	}
	o.changeSched(func(s *sched) { s.nice = nice })
	return nil
}

func (t *Thread) schedSyscall(nr, a0, a1, a2, a3 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	le := binary.LittleEndian
	switch nr {
	case SYS_SCHED_GETAFFINITY:
		o, err := t.schedOf(i(a0), false)
		if err != nil {
			return errno(err), true
		}
		if a1 < 8 || a1&7 != 0 {
			return errno(EINVAL), true
		}
		mask := o.getSched().cpus() & t.P.k.cpuset()
		if mask == 0 {
			mask = t.P.k.cpuset() // the cpuset changed (docker update)
		}
		if t.P.MM.CopyOut(a2, le.AppendUint64(nil, mask)) != nil {
			return errno(EFAULT), true
		}
		return 8, true
	case SYS_SCHED_SETAFFINITY:
		o, err := t.schedOf(i(a0), true)
		if err != nil {
			return errno(err), true
		}
		var b [8]byte
		if t.P.MM.CopyIn(a2, b[:min(a1, 8)]) != nil {
			return errno(EFAULT), true
		}
		mask := le.Uint64(b[:]) & allCPUs()
		if mask&t.P.k.cpuset() == 0 {
			return errno(EINVAL), true // none of the container's cpuset
		}
		if mask == allCPUs() {
			mask = 0
		}
		o.changeSched(func(s *sched) { s.affinity = mask })
		return 0, true
	case SYS_SCHED_SETSCHEDULER, SYS_SCHED_SETPARAM:
		o, err := t.schedOf(i(a0), true)
		if err != nil {
			return errno(err), true
		}
		policy, param := i(a1), a2
		if nr == SYS_SCHED_SETPARAM {
			policy, param = o.getSched().policy, a1
		}
		var b [4]byte
		if param == 0 {
			return errno(EINVAL), true
		}
		if t.P.MM.CopyIn(param, b[:]) != nil {
			return errno(EFAULT), true
		}
		return errno(t.setPolicy(o, policy, i(uint64(le.Uint32(b[:]))))), true
	case SYS_SCHED_GETSCHEDULER:
		o, err := t.schedOf(i(a0), false)
		if err != nil {
			return errno(err), true
		}
		return uint64(o.getSched().policy), true
	case SYS_SCHED_GETPARAM:
		o, err := t.schedOf(i(a0), false)
		if err != nil {
			return errno(err), true
		}
		return errno(t.P.MM.CopyOut(a1, le.AppendUint32(nil, uint32(o.getSched().priority)))), true
	case SYS_SCHED_GET_PRIORITY_MIN, SYS_SCHED_GET_PRIORITY_MAX:
		switch i(a0) {
		case schedFIFO, schedRR:
			if nr == SYS_SCHED_GET_PRIORITY_MIN {
				return 1, true
			}
			return 99, true
		case 0, 3, 5, schedDeadline:
			return 0, true
		}
		return errno(EINVAL), true
	case SYS_SCHED_RR_GET_INTERVAL:
		o, err := t.schedOf(i(a0), false)
		if err != nil {
			return errno(err), true
		}
		ns := uint64(4e6)
		switch o.getSched().policy {
		case schedFIFO:
			ns = 0
		case schedRR:
			ns = 100e6
		}
		return errno(t.P.MM.CopyOut(a1, le.AppendUint64(make([]byte, 8), ns))), true
	case SYS_SCHED_GETATTR:
		o, err := t.schedOf(i(a0), false)
		if err != nil {
			return errno(err), true
		}
		if a2 < 48 || a2 > 4096 || a3 != 0 {
			return errno(EINVAL), true
		}
		s := o.getSched()
		b := make([]byte, min(a2, 56))
		le.PutUint32(b[0:], uint32(len(b)))
		le.PutUint32(b[4:], uint32(s.policy))
		le.PutUint32(b[16:], uint32(s.nice))
		le.PutUint32(b[20:], uint32(s.priority))
		if len(b) == 56 {
			le.PutUint32(b[52:], 1024) // util_max
		}
		return errno(t.P.MM.CopyOut(a1, b)), true
	case SYS_SCHED_SETATTR:
		o, err := t.schedOf(i(a0), true)
		if err != nil {
			return errno(err), true
		}
		b := make([]byte, 48)
		if t.P.MM.CopyIn(a1, b) != nil {
			return errno(EFAULT), true
		}
		if size := le.Uint32(b); size != 0 && size < 48 {
			return errno(E2BIG), true
		}
		policy, nice := i(uint64(le.Uint32(b[4:]))), i(uint64(le.Uint32(b[16:])))
		if err := t.setPolicy(o, policy, i(uint64(le.Uint32(b[20:])))); err != nil {
			return errno(err), true
		}
		if policy == 0 || policy == 3 {
			return errno(t.setNice(o, nice)), true
		}
		return 0, true
	case SYS_GETPRIORITY, SYS_SETPRIORITY:
		ts := t.prioOf(i(a0), i(a1))
		if a0 > 2 {
			return errno(EINVAL), true
		}
		if len(ts) == 0 {
			return errno(ESRCH), true
		}
		if nr == SYS_GETPRIORITY {
			best := 19
			for _, o := range ts {
				best = min(best, o.getSched().nice)
			}
			return uint64(20 - best), true
		}
		var first error
		for _, o := range ts {
			err := t.setNice(o, i(a2))
			if err == nil {
				_, err = t.schedOf(o.TID, true)
			}
			if err != nil && first == nil {
				first = err
			}
		}
		return errno(first), true
	case SYS_IOPRIO_GET:
		return 4, true // IOPRIO_CLASS_NONE, normal
	case SYS_IOPRIO_SET:
		return 0, true
	}
	return 0, false
}

// prioOf are the threads that getpriority and setpriority mean.
func (t *Thread) prioOf(which, who int) []*Thread {
	k := t.P.k
	switch which {
	case 0: // PRIO_PROCESS, really a thread
		if who == 0 {
			return []*Thread{t}
		}
		if o := k.Thread(who); o != nil {
			return []*Thread{o}
		}
		return nil
	}
	if who == 0 {
		if who = t.P.PGID; which == 2 {
			who = int(t.P.Creds.UID)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []*Thread
	for _, o := range k.threads {
		if which == 1 && o.P.PGID == who || which == 2 && int(o.P.creds().UID) == who {
			out = append(out, o)
		}
	}
	return out
}

// affinityList is the affinity as /proc/PID/status shows it.
func (s sched) cpus() uint64 {
	if s.affinity == 0 {
		return allCPUs()
	}
	return s.affinity
}

// cpuList formats a mask as "0-3,6".
func cpuList(mask uint64) string {
	out := ""
	for mask != 0 {
		lo := bits.TrailingZeros64(mask)
		hi := lo
		for hi < 63 && mask&(1<<(hi+1)) != 0 {
			hi++
		}
		if out != "" {
			out += ","
		}
		if out += itoa(lo); hi > lo {
			out += "-" + itoa(hi)
		}
		if hi == 63 {
			break
		}
		mask = mask >> (hi + 1) << (hi + 1)
	}
	return out
}

func (t *Thread) miscSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	case SYS_REBOOT:
		return t.sysReboot(uint32(a0), uint32(a1), uint32(a2)), true
	case SYS_BPF:
		return t.sysBpf(int(int32(a0)), a1, a2), true
	case SYS_SPLICE:
		return t.sysSplice(i(a0), a1, i(a2), a3, a4, i(a5)), true
	case SYS_TEE:
		return t.sysTee(i(a0), i(a1), a2, i(a3)), true
	case SYS_VMSPLICE:
		return t.sysVmsplice(i(a0), a1, i(a2), i(a3)), true
	case SYS_PROCESS_VM_READV, SYS_PROCESS_VM_WRITEV:
		return t.sysProcessVM(i(a0), a1, i(a2), a3, i(a4), a5, nr == SYS_PROCESS_VM_WRITEV), true
	case SYS_KCMP:
		return t.sysKcmp(i(a0), i(a1), i(a2), a3, a4), true
	case SYS_SYNC_FILE_RANGE:
		return errno(t.sysSyncFileRange(i(a0), int64(a1), int64(a2), uint32(a3))), true
	case SYS_READAHEAD:
		f, err := t.getFile(i(a0))
		if err != nil {
			return errno(err), true
		}
		defer f.DecRef()
		if !f.Readable() || f.Inode == nil || !f.Inode.IsReg() {
			return errno(EINVAL), true
		}
		return 0, true
	// No page is ever swapped out: these only check their arguments.
	case SYS_MLOCK2:
		if a2&^1 != 0 { // MLOCK_ONFAULT
			return errno(EINVAL), true
		}
		return t.mappedRange(a0&^4095, a1+a0&4095), true
	case SYS_MLOCKALL:
		const MCL_CURRENT, MCL_FUTURE, MCL_ONFAULT = 1, 2, 4
		if a0 == 0 || a0&^(MCL_CURRENT|MCL_FUTURE|MCL_ONFAULT) != 0 || a0 == MCL_ONFAULT {
			return errno(EINVAL), true
		}
		return 0, true
	case SYS_MUNLOCKALL:
		return 0, true
	// add_key, request_key and keyctl stay ENOSYS, a kernel without
	// keyrings: with EPERM, LTP's key tests (keyctl07, add_key*,
	// request_key*) break instead of skipping, as add_key04 did on keyctl's.
	case SYS_CLOCK_SETTIME, SYS_SETDOMAINNAME, SYS_SYSLOG, SYS_PERF_EVENT_OPEN:
		return errno(EPERM), true // like Docker's containers
	case SYS_ADJTIMEX: // clock_adjtime of CLOCK_REALTIME
		a0, a1 = 0, a0
		fallthrough
	case SYS_CLOCK_ADJTIME:
		var b [208]byte
		if t.P.MM.CopyIn(a1, b[:]) != nil {
			return errno(EFAULT), true
		}
		if binary.LittleEndian.Uint32(b[:]) != 0 { // modes: changes something
			return errno(EPERM), true
		}
		clear(b[:])
		now := t.P.k.clockNow(i(a0))
		le := binary.LittleEndian
		le.PutUint32(b[40:], 0x40)                // STA_UNSYNC
		le.PutUint64(b[72:], uint64(now/1e9))     // time
		le.PutUint64(b[80:], uint64(now%1e9/1e3)) //
		le.PutUint64(b[88:], 10000)               // tick
		if t.P.MM.CopyOut(a1, b[:]) != nil {
			return errno(EFAULT), true
		}
		return 5, true // TIME_ERROR: not synchronized
	}
	return 0, false
}

// sysReboot is reboot as in a PID namespace: the container is the machine.
// Restarting ends its init as if by SIGHUP, halting or powering off as if by
// SIGINT (the status Linux gives the namespace's parent), and the caller
// with it; Ctrl-Alt-Del has no keys to come from.
func (t *Thread) sysReboot(magic1, magic2, cmd uint32) uint64 {
	const (
		cmdRestart  = 0x01234567
		cmdRestart2 = 0xA1B2C3D4
		cmdHalt     = 0xCDEF0123
		cmdPowerOff = 0x4321FEDC
		cmdCADOn    = 0x89ABCDEF
		cmdCADOff   = 0
	)
	if magic1 != 0xfee1dead || magic2 != 672274793 && magic2 != 85072278 && magic2 != 369367448 && magic2 != 537993216 {
		return errno(EINVAL)
	}
	if !t.capable(capSysBoot) {
		return errno(EPERM)
	}
	sig := SIGINT
	switch cmd {
	case cmdCADOn, cmdCADOff:
		return 0
	case cmdRestart, cmdRestart2:
		sig = SIGHUP
	case cmdHalt, cmdPowerOff:
	default:
		return errno(EINVAL)
	}
	k := t.P.k
	k.syncAll()
	if init := k.init; init != nil {
		init.rebootSig.Store(int32(sig))
		t.killProcess(init, SigInfo{Signo: SIGKILL})
	}
	t.sysExitGroup(128 + sig)
	return 0
}
