package kernel

import (
	"testing"

	"github.com/shibukawa/bacon/internal/mm"
)

// A ring buffer that nothing writes is never ready, as on Linux; other
// maps have no poll (POLLERR). Readable, system_server's loops waiting on
// ring buffers spun.
func TestBPFMapReadiness(t *testing.T) {
	const all = POLLIN | POLLOUT | POLLPRI
	ring := &bpfFile{obj: &bpfMap{ring: &mm.SharedObject{}}}
	if r := ring.Readiness(all); r != 0 {
		t.Errorf("ring buffer: %#x, want 0", r)
	}
	hash := &bpfFile{obj: &bpfMap{}}
	if r := hash.Readiness(all); r != POLLERR {
		t.Errorf("hash map: %#x, want POLLERR", r)
	}
}
