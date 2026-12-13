//go:build windows && arm64

package vm_test

import (
	"testing"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vm"
	"github.com/shibukawa/tct/internal/whptest"
)

func TestEL0Syscalls(t *testing.T) {
	whptest.Need(t)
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
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
	if err := v.ResumeAt(base, 0); err != nil {
		t.Fatal(err)
	}
	var out string
	flush := true
	for i := 0; i < 20; i++ {
		var tr vm.Trap
		if err := v.Run(flush, &tr); err != nil {
			t.Fatal(err)
		}
		flush = false
		t.Logf("kind=%d nr=%d %s", tr.Kind, tr.Nr, tr.Info)
		switch tr.Kind {
		case vm.TrapSyscall:
			switch tr.Nr {
			case 64:
				b := make([]byte, tr.Args[2])
				if err := as.CopyIn(tr.Args[1], b); err != nil {
					t.Fatal(err)
				}
				out += string(b)
				v.ReturnSyscall(&tr, uint64(len(b)))
			case 93:
				if tr.Args[0] != 42 || out != msg {
					t.Fatalf("exit %d out %q", tr.Args[0], out)
				}
				return
			}
		case vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault %v", r)
			}
			v.Resume(&tr)
		default:
			t.Fatalf("unexpected trap")
		}
	}
	t.Fatal("too many exits")
}
