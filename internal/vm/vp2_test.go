//go:build windows && arm64

package vm_test

import (
	"runtime"
	"testing"
	"time"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vm"
	"github.com/shibukawa/tct/internal/whp"
)

func TestSecondVP(t *testing.T) {
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	as, _ := mm.New(m.Mem, 1)
	const base = 0x40_0000
	as.MapAnon(base, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text")
	as.Poke(base, arm64.Words(arm64.MOVZ(8, 93, 0), arm64.SVC(0)))
	v0, _ := m.AcquireVCPU()
	defer v0.Release()
	done := make(chan string, 1)
	go func() {
		runtime.LockOSThread()
		v, err := m.AcquireVCPU()
		if err != nil {
			done <- err.Error()
			return
		}
		defer v.Release()
		var act [1]uint64
		err = v.Get([]whp.Reg{whp.InternalActivityState}, act[:])
		t.Logf("vp %d activity=%#x err=%v", v.Index, act[0], err)
		v.SetTTBR0(as.TTBR0())
		v.ResumeUser(base, 0)
		var e vm.Exception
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
		if r != "ok" {
			t.Fatal(r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second VP hung")
	}
}
