package vm_test

import (
	"encoding/binary"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestRemapRAM checks that this process and the guest still share guest RAM
// after it has been mapped onto itself again (remap_darwin_arm64.go).
func TestRemapRAM(t *testing.T) {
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
	const text, data = 0x40_0000, 0x40_1000
	code := arm64.Words(
		arm64.MOVZ(2, data&0xFFFF, 0),
		arm64.MOVK(2, data>>16, 16),
		0xF9400041, // ldr x1, [x2]
		0x91000421, // add x1, x1, #1
		0xF9000041, // str x1, [x2]
		0xAA0103E0, // mov x0, x1
		arm64.MOVZ(8, 93, 0),
		arm64.SVC(0),
	)
	if _, err := as.MapAnon(text, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if _, err := as.MapAnon(data, 4096, mm.PROT_READ|mm.PROT_WRITE, true, "data"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(text, code); err != nil {
		t.Fatal(err)
	}
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
	for i, start := range []uint64{5, 100} {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], start)
		if err := as.Poke(data, b[:]); err != nil {
			t.Fatal(err)
		}
		if !m.Mem.RemapRAM() {
			t.Fatal("remap: machine closed")
		}
		if err := v.ResumeAt(text, 0); err != nil {
			t.Fatal(err)
		}
		var tr vm.Trap
		for flush := i == 0; ; flush = false {
			if err := v.Run(flush, &tr); err != nil {
				t.Fatal(err)
			}
			if tr.Kind == vm.TrapSyscall {
				break
			}
			if tr.Kind != vm.TrapPageFault {
				t.Fatalf("trap %d %s", tr.Kind, tr.Info())
			}
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		}
		if tr.Nr != 93 || tr.Args[0] != start+1 {
			t.Fatalf("syscall %d(%d), want exit(%d)", tr.Nr, tr.Args[0], start+1)
		}
		m.Mem.RemapRAM()
		if err := as.CopyIn(data, b[:]); err != nil {
			t.Fatal(err)
		}
		if got := binary.LittleEndian.Uint64(b[:]); got != start+1 {
			t.Fatalf("host reads %d after the guest stored %d", got, start+1)
		}
	}
}

func TestRemapSelfTest(t *testing.T) {
	if err := vm.RemapSelfTest(); err != nil {
		t.Fatal(err)
	}
}

// TestRemapConcurrent remaps RAM again and again while other threads write
// and read it: no access may fault or lose what it wrote.
func TestRemapConcurrent(t *testing.T) {
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 1 << 30, VCPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	const workers, pages = 8, 65536 // 256 MB
	var pas [workers][]uint64
	for w := range pas {
		for range pages / workers {
			pa, err := m.Mem.AllocPage()
			if err != nil {
				t.Fatal(err)
			}
			pas[w] = append(pas[w], pa)
		}
	}
	stop := make(chan struct{})
	errs := make(chan error, workers)
	for w := range workers {
		go func() {
			for round := uint64(1); ; round++ {
				for i, pa := range pas[w] {
					p := m.Mem.Page(pa)
					want := round<<32 | uint64(i)
					off := int(round*8) % 4096
					binary.LittleEndian.PutUint64(p[off:], want)
					if got := binary.LittleEndian.Uint64(p[off:]); got != want {
						errs <- fmt.Errorf("page %#x: read %#x after writing %#x", pa, got, want)
						return
					}
				}
				select {
				case <-stop:
					errs <- nil
					return
				default:
				}
			}
		}()
	}
	// How long an allocation waits for a remap.
	var slowest time.Duration
	allocDone := make(chan struct{})
	go func() {
		defer close(allocDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			pa, err := m.Mem.AllocPage()
			slowest = max(slowest, time.Since(start))
			if err == nil {
				m.Mem.FreePage(pa)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()
	var all time.Duration
	for range 50 {
		start := time.Now()
		if !m.Mem.RemapRAM() {
			t.Fatal("remapping stopped")
		}
		all = max(all, time.Since(start))
		time.Sleep(time.Millisecond)
	}
	close(stop)
	<-allocDone
	for range workers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d MB in use: slowest remap %v, slowest allocation %v", pages*4096>>20, all, slowest)
}

// TestShareable checks that memory the remap would not keep shared is left
// alone: private memory, and a range that cuts a map entry.
func TestShareable(t *testing.T) {
	b, err := syscall.Mmap(-1, 0, 1<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Munmap(b)
	b[0] = 1
	addr := uintptr(unsafe.Pointer(&b[0]))
	if err := vm.Shareable(addr, 1<<20); err == nil {
		t.Error("private memory is shareable")
	}
	other, err := vm.Alias(addr, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Syscall(syscall.SYS_MUNMAP, other, 1<<20, 0)
	if err := vm.Shareable(addr, 1<<20); err != nil {
		t.Errorf("shared memory: %v", err)
	}
	if err := vm.Shareable(addr, 1<<19); err == nil {
		t.Error("half of an entry is shareable")
	}
}

// TestRemapWhileGuestRuns remaps RAM again and again while the guest writes a
// counter and copies back what this process writes: both must keep seeing
// each other's stores.
func TestRemapWhileGuestRuns(t *testing.T) {
	whptest.Need(t)
	if b := os.Getenv("BACON_BACKEND"); b == "interp" || b == "stub" {
		t.Skip("RemapRAM is for Hypervisor.framework only") // and the guest would take minutes
	}
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.Interpreted() {
		t.Skip("RemapRAM is for Hypervisor.framework only") // the stub, on a Mac that cannot create VMs
	}
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	const text, data, rounds = 0x40_0000, 0x40_4000, 1 << 31
	code := arm64.Words(
		arm64.MOVZ(0, 0, 0),
		arm64.MOVZ(1, rounds&0xFFFF, 0),
		arm64.MOVK(1, rounds>>16, 16),
		arm64.MOVZ(2, data&0xFFFF, 0),
		arm64.MOVK(2, data>>16, 16),
		0x91000400, // loop: add x0, x0, #1
		0xF9000040, // str x0, [x2]       the counter
		0xF9400443, // ldr x3, [x2, #8]   what the host writes
		0xF9000843, // str x3, [x2, #16]  copied back
		0xEB01001F, // cmp x0, x1
		0x54FFFF61, // b.ne loop
		arm64.MOVZ(8, 93, 0),
		arm64.SVC(0),
	)
	if _, err := as.MapAnon(text, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if _, err := as.MapAnon(data, 4096, mm.PROT_READ|mm.PROT_WRITE, true, "data"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(text, code); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(data, make([]byte, 24)); err != nil { // fault the page in
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		v, err := m.AcquireVCPU()
		if err != nil {
			done <- err
			return
		}
		defer v.Release()
		if err := v.SetRoot(as.TTBR0()); err != nil {
			done <- err
			return
		}
		if err := v.ResumeAt(text, 0); err != nil {
			done <- err
			return
		}
		for flush := true; ; flush = false {
			var tr vm.Trap
			if err := v.Run(flush, &tr); err != nil {
				done <- err
				return
			}
			switch tr.Kind {
			case vm.TrapSyscall:
				if tr.Nr != 93 || tr.Args[0] != rounds {
					done <- fmt.Errorf("syscall %d(%d)", tr.Nr, tr.Args[0])
				}
				done <- nil
				return
			case vm.TrapPageFault:
				if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
					done <- fmt.Errorf("fault at %#x: %v", tr.Addr, r)
					return
				}
			default:
				done <- fmt.Errorf("trap %d %s", tr.Kind, tr.Info())
				return
			}
		}
	}()
	word := func(off uint64) uint64 {
		var b [8]byte
		if err := as.CopyIn(data+off, b[:]); err != nil {
			t.Fatal(err)
		}
		return binary.LittleEndian.Uint64(b[:])
	}
	var last, remaps, echoes uint64
	for want := uint64(1); ; want++ {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], want)
		if err := as.Poke(data+8, b[:]); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Second); ; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				if c := word(0); c != rounds {
					t.Fatalf("counter %d after the guest ended, want %d", c, rounds)
				}
				t.Logf("%d remaps, %d values copied back by the guest", remaps, echoes)
				if remaps < 10 || echoes < 10 {
					t.Fatal("too few rounds to tell")
				}
				return
			default:
			}
			if !m.Mem.RemapRAM() {
				t.Fatal("remapping stopped")
			}
			remaps++
			if c := word(0); c < last {
				t.Fatalf("counter went back from %d to %d", last, c)
			} else {
				last = c
			}
			if word(16) == want {
				echoes++
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the guest did not copy back %d (copies %d)", want, word(16))
			}
		}
	}
}
