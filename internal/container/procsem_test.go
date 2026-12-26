package container

import (
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/vm"
)

// Process semantics that programs rely on without seeing them fail: robust
// futexes, death signals and subreapers, pidfds, seccomp, CPU-time timers.
// Each runs a Go program of testdata alone in a container.

// TestRobustFutex runs testdata/robust: locks on the robust list of a thread
// that exits get FUTEX_OWNER_DIED and their waiters are woken.
func TestRobustFutex(t *testing.T) {
	runGuestGo(t, "robust")
}

// TestPdeathsigSubreaper runs testdata/pdeathsig: PR_SET_PDEATHSIG fires as
// the creating thread ends, and orphans go to a PR_SET_CHILD_SUBREAPER
// ancestor instead of init.
func TestPdeathsigSubreaper(t *testing.T) {
	runGuestGo(t, "pdeathsig")
}

// TestPidfd runs testdata/pidfd: pidfd_open, poll, waitid(P_PIDFD),
// pidfd_send_signal, pidfd_getfd and CLONE_PIDFD.
func TestPidfd(t *testing.T) {
	runGuestGo(t, "pidfd")
}

// TestSeccomp runs testdata/seccomp: filters of hand-written BPF and what
// they do, strict mode, TSYNC and inheritance.
func TestSeccomp(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("its SIGSYS handler is arm64 code")
	}
	runGuestGo(t, "seccomp")
}

// TestCPUTimers runs testdata/cputimer: a CPU profile of runtime/pprof, and
// ITIMER_PROF, ITIMER_VIRTUAL and POSIX timers on CPU clocks, go by CPU
// time.
//
// The program exits with 1 if it measured something else. A busy host can
// cause that: the CPU time of a thread includes what the host takes away from
// it (cputime.go), and signals come late. Then it runs again; timers that do
// not go by CPU time fail every time.
func TestCPUTimers(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("its SIGPROF handler is arm64 code")
	}
	g := guestImage(t, "cputimer")
	// Where guest code runs in another process, the Go runtime's system
	// calls cost much on a slow machine (the CI's): looser upper bounds.
	var loose func(*Spec)
	if b, _ := vm.Selected(); b == "stub" || b == "ptrace" || b == "systrap" {
		loose = func(s *Spec) { s.Env = append(s.Env, "CPUTIMER_LOOSE=1") }
	}
	const tries = 5
	for i := 1; ; i++ {
		code, out := guestExit(t, g, []string{"/cputimer"}, loose)
		if code == 0 && out == "ok\n" {
			return
		}
		if code != 1 || i == tries {
			t.Fatalf("try %d: exit code %d, output %q", i, code, out)
		}
		t.Logf("try %d: %q", i, out)
	}
}

// TestCPUSleep runs testdata/cpusleep: clock_nanosleep on CPU clocks.
func TestCPUSleep(t *testing.T) {
	runGuestGo(t, "cpusleep")
}

// TestProcAuxv runs testdata/auxv: /proc/self/auxv is the auxiliary vector
// the program started with (golang.org/x/sys/cpu reads it for HWCAP), in a
// forked child too.
func TestProcAuxv(t *testing.T) {
	runGuestGo(t, "auxv")
}

// TestCmdlineFromMemory runs testdata/cmdline: /proc/self/cmdline shows
// what a program wrote over its argv.
func TestCmdlineFromMemory(t *testing.T) {
	runGuest(t, guestImage(t, "cmdline"), []string{"/cmdline", "two"}, nil)
}
