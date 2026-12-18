package a64

import (
	"testing"
	"unsafe"
)

// BenchmarkLoop interprets a loop of typical integer code: loads, stores,
// arithmetic and a branch.
func BenchmarkLoop(b *testing.B) {
	raw := make([]byte, 4*PageSize)
	off := (PageSize - int(uintptr(unsafe.Pointer(&raw[0])))%PageSize) % PageSize
	mem := raw[off : off+3*PageSize]
	code := []uint32{
		0xF9400022, // ldr x2, [x1]
		0x91000442, // add x2, x2, #1
		0xF9000022, // str x2, [x1]
		0x8B020063, // add x3, x3, x2
		0xD1000400, // sub x0, x0, #1
		0xB5FFFF60, // cbnz x0, loop (-5 insns)
		0xD4000001, // svc #0
	}
	for i, w := range code {
		*(*uint32)(unsafe.Pointer(&mem[4*i])) = w
	}
	c := &CPU{Bus: bufBus{unsafe.Pointer(&mem[0]), uintptr(len(mem))}}
	base := uint64(uintptr(unsafe.Pointer(&mem[0])))
	const iters = 1 << 20
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.PC = base
		c.X[0] = iters
		c.X[1] = base + PageSize
		x := c.Run()
		if x.Kind != ExcSVC {
			b.Fatal(x)
		}
	}
	b.ReportMetric(float64(b.N)*iters*6/b.Elapsed().Seconds()/1e6, "MIPS")
}
