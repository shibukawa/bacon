//go:build arm64

package vm_test

import (
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestLoadFileGuestWrite loads RAM from a file and lets the guest read and
// write a page mapped from it: the guest sees the saved contents, its write
// reaches the host's view of the page, and not the file.
func TestLoadFileGuestWrite(t *testing.T) {
	whptest.Need(t)
	cfg := vm.Config{RAM: 64 << 20, VCPU: 2}
	src, err := vm.NewMachine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const saved, written = 0x1122334455667788, 0xbeef
	var pas []uint64
	for range 600 { // more than a chunk
		pa, err := src.Mem.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		binary.LittleEndian.PutUint64(src.Mem.Page(pa), saved)
		pas = append(pas, pa)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "mem"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Write(make([]byte, vm.SaveAlign))
	img, err := src.Mem.Save(f)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := f.Stat()
	n := fi.Size() - vm.SaveAlign
	src.Close()

	m, err := vm.NewMachine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	before := vm.FilesMapped()
	if _, err := m.Load(io.NewSectionReader(f, vm.SaveAlign, n), img); err != nil {
		t.Fatal(err)
	}
	if vm.FilesMapped() == before {
		t.Skip("no chunk was mapped from the file on this system")
	}
	pa := pas[len(pas)-1]

	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	const text, data = 0x40_0000, 0x50_0000
	code := arm64.Words(
		arm64.MOVZ(1, data>>16, 16),
		0xF9400022, // ldr x2, [x1]
		arm64.MOVZ(0, written, 0),
		0xF9000020, // str x0, [x1]
		arm64.MOVZ(8, 93, 0),
		arm64.SVC(0),
	)
	if _, err := as.MapAnon(text, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(text, code); err != nil {
		t.Fatal(err)
	}
	if err := as.MapFixedPage(data, pa, mm.PROT_READ|mm.PROT_WRITE, "data"); err != nil {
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
	if err := v.ResumeAt(text, 0); err != nil {
		t.Fatal(err)
	}
	flush := true
	for range 20 {
		var tr vm.Trap
		if err := v.Run(flush, &tr); err != nil {
			t.Fatal(err)
		}
		flush = false
		switch tr.Kind {
		case vm.TrapSyscall:
			if tr.Nr != 93 {
				t.Fatalf("syscall %d", tr.Nr)
			}
			if tr.Args[2] != saved {
				t.Errorf("guest read %#x, want %#x", tr.Args[2], uint64(saved))
			}
			if got := binary.LittleEndian.Uint64(m.Mem.Page(pa)); got != written {
				t.Errorf("host sees %#x after the guest wrote %#x", got, written)
			}
			ram := make([]byte, n)
			f.ReadAt(ram, vm.SaveAlign)
			for off := 0; off < len(ram); off += arm64.PageSize {
				if v := binary.LittleEndian.Uint64(ram[off:]); v == written {
					t.Errorf("the guest's write reached the file at %d", off)
				}
			}
			return
		case vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
			v.Resume(&tr)
		default:
			t.Fatalf("unexpected trap %d %s", tr.Kind, tr.Info())
		}
	}
	t.Fatal("too many exits")
}
