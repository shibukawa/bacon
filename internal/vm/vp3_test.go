//go:build windows && arm64

package vm_test

import (
	"runtime"
	"testing"
	"time"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vm"
	"github.com/shibukawa/tct/internal/whptest"
)

// VP0 spins in the guest while VP1 is acquired and run.
func TestConcurrentVP(t *testing.T) {
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	as, _ := mm.New(m.Mem, 1)
	const base = 0x40_0000
	as.MapAnon(base, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text")
	as.Poke(base, arm64.Words(arm64.B(0), arm64.MOVZ(8, 93, 0), arm64.SVC(0)))
	started := make(chan *vm.VCPU)
	go func() {
		runtime.LockOSThread()
		v, _ := m.AcquireVCPU()
		v.SetRoot(as.TTBR0())
		v.ResumeAt(base, 0) // spins forever
		started <- v
		var e vm.Trap
		err := v.Run(true, &e)
		t.Logf("vp0 run returned: %v", err)
	}()
	v0 := <-started
	time.Sleep(100 * time.Millisecond)
	done := make(chan string, 1)
	go func() {
		runtime.LockOSThread()
		t0 := time.Now()
		v, err := m.AcquireVCPU()
		t.Logf("acquire took %v err=%v", time.Since(t0), err)
		if err != nil {
			done <- err.Error()
			return
		}
		v.SetRoot(as.TTBR0())
		v.ResumeAt(base+4, 0)
		var e vm.Trap
		err = v.Run(true, &e)
		if err != nil {
			done <- err.Error()
			return
		}
		done <- "ok"
	}()
	select {
	case r := <-done:
		t.Log(r)
	case <-time.After(5 * time.Second):
		t.Error("second VP hung while first runs")
	}
	v0.Cancel()
	time.Sleep(100 * time.Millisecond)
}
