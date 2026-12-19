package winstub

import (
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestWaitStackMoves waits at many depths of the stacks of new goroutines,
// so that some stacks grow, and so move, on the way into the system call.
// What the kernel reads through pointers (the handles, the timeout) must not
// be left behind in the old stack. That often still has the right values, so
// the test runs itself with GODEBUG=efence=1, which makes it inaccessible.
func TestWaitStackMoves(t *testing.T) {
	const child = "BACON_TEST_STACK_MOVES"
	if os.Getenv(child) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWaitStackMoves$", "-test.timeout=1m")
		cmd.Env = append(os.Environ(), child+"=1", "GODEBUG=efence=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out[:min(len(out), 3000)])
		}
		return
	}
	ev, err := windows.CreateEvent(nil, 1, 1, nil) // signaled, and stays so
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(ev)
	never, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(never)
	dbg, err := NewDebugObject()
	if err != nil {
		t.Fatal(err)
	}
	defer dbg.Close()
	waitAny := func() {
		hs := [2]windows.Handle{never, ev}
		if i, err := WaitAny(hs[:], time.Second); err != nil || i != 1 {
			t.Errorf("WaitAny: %d, %v; want 1", i, err)
		}
	}
	wait := func() {
		if _, ok, err := dbg.Wait(time.Millisecond); err != nil || ok {
			t.Errorf("DebugObject.Wait: %v, %v; want a timeout", ok, err)
		}
	}
	for small := range 16 {
		var wg sync.WaitGroup
		for big := range 400 {
			wg.Go(func() { deeper(big, small, waitAny) })
			wg.Go(func() { deeper(big, small, wait) })
		}
		wg.Wait()
	}
}

// deeper calls f with big frames of one size and small ones of another, 16
// bytes less, on the stack.
//
//go:noinline
func deeper(big, small int, f func()) byte {
	var b [32]byte
	b[big%32] = 1
	if big == 0 {
		return deeperSmall(small, f)
	}
	return deeper(big-1, small, f) + b[small%32]
}

//go:noinline
func deeperSmall(small int, f func()) byte {
	var b [16]byte
	b[small%16] = 1
	if small == 0 {
		f()
		return b[0]
	}
	return deeperSmall(small-1, f) + b[small%16]
}
