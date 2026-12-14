//go:build darwin && arm64

package hvf

import (
	"testing"
	"unsafe"

	"github.com/shibukawa/bacon/internal/cfunc"
)

// What C gets pointers to; globals, because do needs memory that does not move.
var (
	testTimes [3][2]int64
	testCalls [5]call
	testArgs  [2]uintptr
)

// TestCallList checks the assembly with C library functions, so it runs
// without the entitlement.
func TestCallList(t *testing.T) {
	var (
		gettime = cfunc.New("", "clock_gettime").Addr() // (id, *timespec), 0 if it worked
		abs     = cfunc.New("", "abs").Addr()
		ts      = &testTimes
		at      = func(i int) [3]uintptr { return [3]uintptr{0, uintptr(unsafe.Pointer(&ts[i]))} }
	)
	*ts = [3][2]int64{}
	testCalls = [5]call{
		{fn: gettime, a: at(0)},
		{fn: abs, a: [3]uintptr{1 << 32}}, // only the low 32 bits count
		{fn: gettime, a: at(1)},
		{fn: abs, a: [3]uintptr{7}}, // "fails"
		{fn: gettime, a: at(2)},
	}
	if r := do(testCalls[:], &testArgs); r != 7 {
		t.Errorf("result %d, want 7", r)
	}
	if ts[0][0] == 0 || ts[1][0] == 0 {
		t.Errorf("calls before the failing one were skipped: %v", *ts)
	}
	if ts[2][0] != 0 {
		t.Error("a call after the failing one was made")
	}
	if n := testing.AllocsPerRun(100, func() { do(testCalls[:1], &testArgs) }); n != 0 {
		t.Errorf("%v allocations per list", n)
	}
}
