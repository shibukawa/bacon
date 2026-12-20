//go:build arm64

package vm_test

import (
	"testing"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestGuestCounter checks GuestCounter against the counter the guest reads
// itself: the kernel's clocks rely on it (calibration of the vDSO).
func TestGuestCounter(t *testing.T) {
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	const base = 0x40_0000
	code := arm64.Words(
		0xD53BE040, // mrs x0, cntvct_el0
		arm64.SVC(0),
	)
	if _, err := as.MapAnon(base, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(base, code); err != nil {
		t.Fatal(err)
	}
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	v.SetRoot(as.TTBR0())
	v.ResumeAt(base, 0)
	flush := true
	for {
		var tr vm.Trap
		if err := v.Run(flush, &tr); err != nil {
			t.Fatal(err)
		}
		flush = false
		switch tr.Kind {
		case vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault %v", r)
			}
			v.Resume(&tr)
			continue
		case vm.TrapSyscall:
		default:
			t.Fatalf("trap %d %s", tr.Kind, tr.Info())
		}
		g, err := v.GuestCounter()
		if err != nil {
			t.Fatal(err)
		}
		read := tr.Args[0]
		// GuestCounter is the counter at the exit or later, never before.
		if d := g - read; int64(d) < 0 || d > arm64.CounterFreq() {
			t.Fatalf("guest read %d, GuestCounter %d (diff %d ticks)", read, g, int64(d))
		}
		return
	}
}
