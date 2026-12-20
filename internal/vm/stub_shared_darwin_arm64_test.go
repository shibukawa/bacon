package vm

import (
	"os"
	"testing"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mach"
	"github.com/shibukawa/bacon/internal/pcache"
)

// TestStubShared runs code in a block of the shared page cache, which reads
// another block: the stub maps that from the cache's memory entry. A store
// to it faults and changes nothing.
func TestStubShared(t *testing.T) {
	t.Setenv("BACON_BACKEND", "stub")
	if os.Getenv("BACON_STUB") == "" {
		t.Skip("no stub (BACON_STUB)")
	}
	if CacheUnit() != pcache.BlockSize {
		t.Fatalf("CacheUnit %d", CacheUnit())
	}
	c, err := pcache.OpenUnit(t.TempDir(), 8<<20, CacheUnit())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	m, err := NewMachine(Config{RAM: 64 << 20, VCPU: 1, Shared: c})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	tables, err := arm64.New(m.Mem, false)
	if err != nil {
		t.Fatal(err)
	}
	const base = stubLow // what the stub maps natively
	var pas [2]uint64
	for i := range pas {
		k := pcache.Key{Layer: 1, Off: uint64(i) * pcache.BlockSize, N: pcache.BlockSize}
		for off := uint64(0); off < pcache.BlockSize; off += pcache.PageSize {
			pa, ok := m.Mem.SharedGetBlock(k, off, func(b []byte) {
				// ldr x0, [x9]; svc; str x0, [x10]; svc
				copy(b, arm64.Words(0xF9400120, arm64.SVC(0), 0xF9000140, arm64.SVC(0)))
				b[pcache.PageSize+16] = byte(i) + 1
			})
			if !ok {
				t.Fatal("no page from the shared cache")
			}
			if off == 0 {
				pas[i] = pa
			}
			prot := arm64.ProtRead
			if i == 0 {
				prot |= arm64.ProtExec
			}
			if err := tables.Map(base+k.Off+off, pa, prot, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	if err := v.SetRoot(tables.Root); err != nil {
		t.Fatal(err)
	}
	const data = base + pcache.BlockSize
	r := NewUserRegs(base, 0)
	r.X[9], r.X[10] = data+pcache.PageSize+16, data+pcache.PageSize+16
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	var tr Trap
	if err := v.Run(true, &tr); err != nil {
		t.Fatal(err)
	}
	if err := v.GetRegs(&r); err != nil {
		t.Fatal(err)
	}
	if tr.Kind != TrapSyscall || r.X[0] != 2 {
		t.Fatalf("trap %v (%s), x0 %d, want 2", tr.Kind, tr.Info(), r.X[0])
	}
	// Not interpreted, which would give the same.
	if pa := m.st.procs[0].ramOf[data]; pa != pas[1] {
		t.Errorf("the stub has %#x mapped, want the cache's block at %#x", pa, pas[1])
	}
	// Guest code can reach vm_protect in the stub: it must not be able to
	// make the mapping writable, as other containers have the pages too.
	task := m.st.procs[0].stub.Task
	for _, prot := range []int32{mach.ProtRead | mach.ProtWrite, mach.ProtRead | mach.ProtExec} {
		if err := mach.Protect(task, data, blockSize, prot); err == nil {
			t.Errorf("the stub's mapping of the cache got protection %#x", prot)
		}
	}
	r.X[0] = 99
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	if err := v.Run(false, &tr); err != nil {
		t.Fatal(err)
	}
	if tr.Kind != TrapPageFault || !tr.Write {
		t.Errorf("store to the cache: trap %v (%s)", tr.Kind, tr.Info())
	}
	if b := c.Page(1)[pcache.PageSize+16]; b != 2 {
		t.Errorf("the guest changed the shared cache: %d", b)
	}
}
