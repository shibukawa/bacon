//go:build amd64 || arm64

package vm_test

import (
	"encoding/binary"
	"os"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// fileWindow makes a window of size bytes on a file of its own, from its
// third page on.
func fileWindow(t *testing.T, m *vm.Machine, size int) (w *vm.Window, mem []byte, freed *bool) {
	t.Helper()
	const off = 3 << 12
	fd, err := unix.MemfdCreate("window", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "window")
	if err := f.Truncate(off + int64(size)); err != nil {
		t.Fatal(err)
	}
	mem, err = unix.Mmap(fd, off, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	freed = new(bool)
	w, err = m.Mem.AddFileWindow(f, off, hostAddr(mem), uint64(size), true, func() {
		unix.Munmap(mem)
		f.Close()
		*freed = true
	})
	if err != nil {
		t.Fatal(err)
	}
	return w, mem, freed
}

// TestFileWindow has the guest read and write GPU memory, or what stands for
// it here: a file that came after the machine. Then another file takes its
// place, at the same addresses of the guest, virtual and physical.
func TestFileWindow(t *testing.T) {
	whptest.Need(t)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	t.Log(backendName(m))
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	const (
		code  = 0x40_0000
		va    = 0x7000_0000
		pages = 1300 // more than one mapping of a stub
		size  = pages << 12
	)
	if _, err := as.MapAnon(code, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(code, windowCode); err != nil {
		t.Fatal(err)
	}
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	useSpace(t, v, as)
	lastPA := uint64(0)
	for round := range uint64(3) {
		w, mem, freed := fileWindow(t, m, size)
		if round > 0 && w.PA != lastPA {
			t.Errorf("window at %#x, was at %#x: the test does not test that", w.PA, lastPA)
		}
		lastPA = w.PA
		obj := mm.NewHostObject(m.Mem, w.PA, pages)
		if round > 0 {
			obj.SetFaultAround(512)
		}
		if _, err := as.Mmap(va, size, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_SHARED|mm.MAP_FIXED, nil, 0, obj, ""); err != nil {
			t.Fatal(err)
		}
		obj.Release()
		for i, p := range [][2]int{{5, 1290}, {0, 1299}, {700, 6}, {1, 2}} {
			from, to := p[0]<<12+16, p[1]<<12+8
			want := round<<32 | uint64(i) + 1
			binary.LittleEndian.PutUint64(mem[from:], want)
			if got := copyInGuest(t, v, as, code, va+uint64(from), va+uint64(to)); got != want {
				t.Errorf("round %d: the guest read %#x at page %d, want %#x", round, got, p[0], want)
			}
			if got := binary.LittleEndian.Uint64(mem[to:]); got != want {
				t.Errorf("round %d: the guest's store at page %d is %#x, want %#x", round, p[1], got, want)
			}
		}
		if err := as.Munmap(va, size); err != nil {
			t.Fatal(err)
		}
		as.ReleasePending()
		m.Mem.PutWindow(w)
		if !*freed {
			t.Fatal("the window was not given back")
		}
	}
	// Nothing is there any more.
	setWindowRegs(t, v, code, va, va)
	var tr vm.Trap
	for flush := true; ; flush = false {
		if err := v.Run(flush, &tr); err != nil {
			t.Fatal(err)
		}
		if tr.Kind == vm.TrapPageFault && tr.Exec {
			as.HandleFault(tr.Addr, tr.Write, tr.Exec)
			v.Resume(&tr)
			continue
		}
		break
	}
	if tr.Kind != vm.TrapPageFault || tr.Addr != va {
		t.Errorf("after the window: trap %v at %#x (%s)", tr.Kind, tr.Addr, tr.Info())
	}
}

// copyInGuest runs windowCode: it copies 8 bytes and makes a system call
// with them.
func copyInGuest(t *testing.T, v *vm.VCPU, as *mm.AddressSpace, code, from, to uint64) uint64 {
	t.Helper()
	setWindowRegs(t, v, code, from, to)
	for i := range 20 {
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		switch tr.Kind {
		case vm.TrapPageFault:
			if res := as.HandleFault(tr.Addr, tr.Write, tr.Exec); res != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, res)
			}
			v.Resume(&tr)
		case vm.TrapSyscall:
			return tr.Args[0]
		default:
			t.Fatalf("trap %v (%s)", tr.Kind, tr.Info())
		}
	}
	t.Fatal("too many exits")
	return 0
}

func hostAddr(b []byte) uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(b))) }
