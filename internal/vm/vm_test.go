//go:build windows && arm64

package vm_test

import (
	"testing"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vm"
)

func TestEL0Syscalls(t *testing.T) {
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	const base = 0x40_0000
	msg := "hello from EL0\n"
	code := arm64.Words(
		arm64.MOVZ(0, 1, 0),
		arm64.ADR(1, 4*7),
		arm64.MOVZ(2, uint16(len(msg)), 0),
		arm64.MOVZ(8, 64, 0),
		arm64.SVC(0),
		arm64.MOVZ(0, 42, 0),
		arm64.MOVZ(8, 93, 0),
		arm64.SVC(0),
	)
	code = append(code[:len(code)-0], []byte(msg)...)
	// Fix ADR: it is at index 1, message at offset 32 -> delta 28.
	if _, err := as.MapAnon(base, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(base, code); err != nil {
		t.Fatal(err)
	}
	// Fault test: a stack page that is demand-allocated.
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	if err := v.SetTTBR0(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
	if err := v.ResumeUser(base, 0); err != nil {
		t.Fatal(err)
	}
	var out string
	flush := true
	for i := 0; i < 20; i++ {
		var e vm.Exception
		if err := v.Run(flush, &e); err != nil {
			t.Fatal(err)
		}
		flush = false
		ec := arm64.ESRClass(e.ESR)
		t.Logf("vector=%d ec=%#x esr=%#x elr=%#x far=%#x x8=%d", e.Vector, ec, e.ESR, e.ELR, e.FAR, e.X[8])
		switch ec {
		case arm64.ECSVC64:
			switch e.X[8] {
			case 64:
				b := make([]byte, e.X[2])
				if err := as.CopyIn(e.X[1], b); err != nil {
					t.Fatal(err)
				}
				out += string(b)
				v.ReturnToUser(e.ELR, e.SPSR, uint64(len(b)))
			case 93:
				if e.X[0] != 42 || out != msg {
					t.Fatalf("exit %d out %q", e.X[0], out)
				}
				return
			}
		case arm64.ECIAbortLower, arm64.ECDAbortLower:
			r := as.HandleFault(e.FAR, arm64.AbortWnR(e.ESR), ec == arm64.ECIAbortLower)
			if r != mm.FaultHandled {
				t.Fatalf("fault %v", r)
			}
			v.ResumeUser(e.ELR, e.SPSR)
		default:
			t.Fatalf("unexpected exception")
		}
	}
	t.Fatal("too many exits")
}
