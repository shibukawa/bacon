// Command cputimer checks timers on CPU time: a CPU profile of runtime/pprof
// has samples in proportion to the work, ITIMER_PROF and ITIMER_VIRTUAL fire
// while the program computes and not while it sleeps, as do POSIX timers on
// CLOCK_PROCESS_CPUTIME_ID and CLOCK_THREAD_CPUTIME_ID (which counts only
// its thread). It prints "ok" or what went wrong.
//
// It runs on arm64 only: the SIGPROF handler is machine code (Go's own
// takes SIGPROF for its profiler).
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
)

const (
	itimerVirtual = 1
	itimerProf    = 2

	clockProcessCPU = 2
	clockThreadCPU  = 3
	sigevSignal     = 0
	sigevThreadID   = 4
)

func init() { runtime.LockOSThread() }

var sink uint64

// busy computes for d of wall time on this thread.
func busy(d time.Duration) {
	end := time.Now().Add(d)
	x := sink
	for time.Now().Before(end) {
		for i := 0; i < 10000; i++ {
			x = x*6364136223846793005 + 1442695040888963407
		}
	}
	sink = x
}

func cpuNow(clock int) time.Duration {
	var ts syscall.Timespec
	syscall.Syscall(syscall.SYS_CLOCK_GETTIME, uintptr(clock), uintptr(unsafe.Pointer(&ts)), 0)
	return time.Duration(ts.Nano())
}

func main() {
	profile()
	itimers()
	posixTimers()
	fmt.Println("ok")
}

// profile: runtime/pprof samples at 100 Hz of CPU time (per thread, with
// timer_create on CLOCK_THREAD_CPUTIME_ID).
func profile() {
	var buf bytes.Buffer
	if err := pprof.StartCPUProfile(&buf); err != nil {
		fail("StartCPUProfile: %v", err)
	}
	start := cpuNow(clockProcessCPU)
	busy(300 * time.Millisecond)
	time.Sleep(300 * time.Millisecond) // no samples
	done := make(chan struct{})
	go func() { // on another thread, at once
		runtime.LockOSThread()
		busy(300 * time.Millisecond)
		close(done)
	}()
	busy(300 * time.Millisecond)
	<-done
	spent := cpuNow(clockProcessCPU) - start
	pprof.StopCPUProfile()
	n := samples(buf.Bytes())
	want := int(spent / (10 * time.Millisecond))
	if n < want/2 || n > want*3/2 {
		fail("a CPU profile of %v of CPU time has %d samples, want about %d", spent, n, want)
	}
}

// samples counts the samples of a profile (gzipped profile.proto: Sample is
// field 2, its values field 2, the first value the count).
func samples(b []byte) int {
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		fail("profile: %v", err)
	}
	p, err := io.ReadAll(z)
	if err != nil {
		fail("profile: %v", err)
	}
	total := 0
	for len(p) > 0 {
		field, wire, n := key(p)
		p = p[n:]
		switch wire {
		case 0:
			_, n = binary.Uvarint(p)
			p = p[n:]
		case 1:
			p = p[8:]
		case 5:
			p = p[4:]
		case 2:
			l, n := binary.Uvarint(p)
			msg := p[n : n+int(l)]
			p = p[n+int(l):]
			if field == 2 {
				total += firstValue(msg)
			}
		default:
			fail("profile: wire type %d", wire)
		}
	}
	return total
}

func key(p []byte) (field, wire, n int) {
	k, n := binary.Uvarint(p)
	return int(k >> 3), int(k & 7), n
}

func firstValue(msg []byte) int {
	for len(msg) > 0 {
		field, wire, n := key(msg)
		msg = msg[n:]
		switch {
		case field == 2 && wire == 2: // packed
			l, n := binary.Uvarint(msg)
			v, _ := binary.Uvarint(msg[n:])
			_ = l
			return int(v)
		case field == 2 && wire == 0:
			v, _ := binary.Uvarint(msg)
			return int(v)
		case wire == 0:
			_, n = binary.Uvarint(msg)
			msg = msg[n:]
		case wire == 2:
			l, n := binary.Uvarint(msg)
			msg = msg[n+int(l):]
		default:
			return 0
		}
	}
	return 0
}

type itimerval struct{ interval, value syscall.Timeval }

func setitimer(which int, interval, value time.Duration) {
	v := itimerval{syscall.NsecToTimeval(int64(interval)), syscall.NsecToTimeval(int64(value))}
	if _, _, e := syscall.Syscall(syscall.SYS_SETITIMER, uintptr(which), uintptr(unsafe.Pointer(&v)), 0); e != 0 {
		fail("setitimer: %v", e)
	}
}

func getitimer(which int) (interval, value time.Duration) {
	var v itimerval
	if _, _, e := syscall.Syscall(syscall.SYS_GETITIMER, uintptr(which), uintptr(unsafe.Pointer(&v)), 0); e != 0 {
		fail("getitimer: %v", e)
	}
	return time.Duration(v.interval.Nano()), time.Duration(v.value.Nano())
}

var profs atomic.Uint64

// countSIGPROF puts a handler of machine code in place of Go's that counts
// SIGPROF in profs, and returns a function that puts Go's back.
func countSIGPROF() func() {
	mem, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		fail("mmap: %v", err)
	}
	a := uint64(uintptr(unsafe.Pointer(&profs)))
	code := []uint32{
		arm64.MOVZ(3, uint16(a), 0), arm64.MOVK(3, uint16(a>>16), 16),
		arm64.MOVK(3, uint16(a>>32), 32), arm64.MOVK(3, uint16(a>>48), 48),
		arm64.MOVZ(4, 1, 0),
		0xF8240065, // ldadd x4, x5, [x3]
		0xD65F03C0, // ret
		arm64.MOVZ(8, uint16(syscall.SYS_RT_SIGRETURN), 0), arm64.SVC(0),
	}
	for i, w := range code {
		binary.LittleEndian.PutUint32(mem[4*i:], w)
	}
	if err := syscall.Mprotect(mem, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		fail("mprotect: %v", err)
	}
	base := uint64(uintptr(unsafe.Pointer(&mem[0])))
	type sigaction struct{ handler, flags, restorer, mask uint64 }
	act := sigaction{base, 0x4 | 0x04000000 | 0x08000000 | 0x10000000, base + 4*7, 0} // SA_SIGINFO|SA_RESTORER|SA_ONSTACK|SA_RESTART
	var old sigaction
	if _, _, e := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGPROF), uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&old)), 8, 0, 0); e != 0 {
		fail("rt_sigaction: %v", e)
	}
	return func() {
		syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGPROF), uintptr(unsafe.Pointer(&old)), 0, 8, 0, 0)
	}
}

func itimers() {
	// The value goes down with CPU time only.
	setitimer(itimerProf, 0, 10*time.Second)
	busy(200 * time.Millisecond)
	_, v1 := getitimer(itimerProf)
	time.Sleep(200 * time.Millisecond)
	_, v2 := getitimer(itimerProf)
	if used := 10*time.Second - v1; used < 100*time.Millisecond || used > 400*time.Millisecond {
		fail("ITIMER_PROF went down by %v in 200 ms of work", used)
	}
	if v1-v2 > 30*time.Millisecond {
		fail("ITIMER_PROF went down by %v while sleeping", v1-v2)
	}
	if iv, v := getitimer(itimerVirtual); iv != 0 || v != 0 {
		fail("ITIMER_VIRTUAL unarmed: %v %v", iv, v)
	}
	setitimer(itimerProf, 0, 0)
	if _, v := getitimer(itimerProf); v != 0 {
		fail("ITIMER_PROF disarmed: %v", v)
	}

	restore := countSIGPROF()
	setitimer(itimerProf, 10*time.Millisecond, 10*time.Millisecond)
	if iv, _ := getitimer(itimerProf); iv != 10*time.Millisecond {
		fail("ITIMER_PROF interval %v", iv)
	}
	busy(300 * time.Millisecond)
	n := profs.Load()
	time.Sleep(300 * time.Millisecond)
	idle := profs.Load() - n
	setitimer(itimerProf, 0, 0)
	restore()
	if n < 15 || n > 45 {
		fail("ITIMER_PROF fired %d times in 300 ms of work at 100 Hz", n)
	}
	if idle > 2 {
		fail("ITIMER_PROF fired %d times while sleeping", idle)
	}

	vt := make(chan os.Signal, 100)
	signal.Notify(vt, syscall.SIGVTALRM)
	setitimer(itimerVirtual, 20*time.Millisecond, 20*time.Millisecond)
	busy(300 * time.Millisecond)
	nv := len(vt)
	time.Sleep(300 * time.Millisecond)
	idleV := len(vt) - nv
	setitimer(itimerVirtual, 0, 0)
	signal.Stop(vt)
	// Signals that do not queue may merge; at least some came.
	if nv < 5 || nv > 25 {
		fail("ITIMER_VIRTUAL fired %d times in 300 ms of work at 50 Hz", nv)
	}
	if idleV > 1 {
		fail("ITIMER_VIRTUAL fired %d times while sleeping", idleV)
	}
}

type sigevent struct {
	value  uint64
	signo  int32
	notify int32
	tid    int32
	_      [44]byte
}

func timerCreate(clock int, ev *sigevent) int {
	var id int32
	if _, _, e := syscall.Syscall(syscall.SYS_TIMER_CREATE, uintptr(clock), uintptr(unsafe.Pointer(ev)), uintptr(unsafe.Pointer(&id))); e != 0 {
		fail("timer_create(%d): %v", clock, e)
	}
	return int(id)
}

func timerSet(id int, interval, value time.Duration) {
	spec := [2]syscall.Timespec{syscall.NsecToTimespec(int64(interval)), syscall.NsecToTimespec(int64(value))}
	if _, _, e := syscall.Syscall6(syscall.SYS_TIMER_SETTIME, uintptr(id), 0, uintptr(unsafe.Pointer(&spec)), 0, 0, 0); e != 0 {
		fail("timer_settime: %v", e)
	}
}

func timerLeft(id int) time.Duration {
	var spec [2]syscall.Timespec
	syscall.Syscall(syscall.SYS_TIMER_GETTIME, uintptr(id), uintptr(unsafe.Pointer(&spec)), 0)
	return time.Duration(spec[1].Nano())
}

func posixTimers() {
	usr := make(chan os.Signal, 100)
	signal.Notify(usr, syscall.SIGUSR1, syscall.SIGUSR2)
	defer signal.Stop(usr)
	count := func() (n1, n2 int) {
		for {
			select {
			case s := <-usr:
				if s == syscall.SIGUSR1 {
					n1++
				} else {
					n2++
				}
			default:
				return
			}
		}
	}

	// The process's CPU time: fires while it computes.
	pid := timerCreate(clockProcessCPU, &sigevent{signo: int32(syscall.SIGUSR2), notify: sigevSignal})
	timerSet(pid, 20*time.Millisecond, 20*time.Millisecond)
	busy(300 * time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	_, n := count()
	time.Sleep(300 * time.Millisecond)
	_, idle := count()
	syscall.Syscall(syscall.SYS_TIMER_DELETE, uintptr(pid), 0, 0)
	if n < 5 || n > 25 || idle > 1 {
		fail("CLOCK_PROCESS_CPUTIME_ID at 50 Hz: %d in 300 ms of work, %d asleep", n, idle)
	}

	// A thread's CPU time, created on that thread: it sleeps, nothing
	// fires though this one computes; then it computes.
	tidc, work, done := make(chan int), make(chan struct{}), make(chan struct{})
	var tid int
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		id := timerCreate(clockThreadCPU, &sigevent{signo: int32(syscall.SIGUSR1), notify: sigevThreadID, tid: int32(syscall.Gettid())})
		timerSet(id, 20*time.Millisecond, 20*time.Millisecond)
		tidc <- id
		<-work
		busy(300 * time.Millisecond)
		close(done)
	}()
	tid = <-tidc
	left := timerLeft(tid)
	busy(300 * time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	if n, _ := count(); n != 0 {
		fail("CLOCK_THREAD_CPUTIME_ID of a sleeping thread fired %d times", n)
	}
	if l := timerLeft(tid); l < left-5*time.Millisecond {
		fail("CLOCK_THREAD_CPUTIME_ID of a sleeping thread went from %v to %v", left, l)
	}
	close(work)
	<-done
	time.Sleep(20 * time.Millisecond)
	if n, _ := count(); n < 5 || n > 25 {
		fail("CLOCK_THREAD_CPUTIME_ID at 50 Hz: %d in 300 ms of its work", n)
	}
	syscall.Syscall(syscall.SYS_TIMER_DELETE, uintptr(tid), 0, 0)
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
