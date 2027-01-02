package vm

import "testing"

// ZeroScan finds a page zero only once the host backs it, and not after it
// is written.
func TestZeroScan(t *testing.T) {
	m, err := NewPhysMem(0x4000_0000, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.NewZeroScan() == nil {
		t.Skip("the host cannot tell which pages it backs")
	}
	pa, err := m.AllocPage()
	if err != nil {
		t.Fatal(err)
	}
	if m.NewZeroScan().Zero(pa) {
		t.Error("a page the host does not back yet was read")
	}
	p := m.Page(pa)
	p[10] = 1
	if m.NewZeroScan().Zero(pa) {
		t.Error("a written page is zero")
	}
	p[10] = 0
	if !m.NewZeroScan().Zero(pa) {
		t.Error("a zeroed page is not zero")
	}
	if m.NewZeroScan().Zero(m.Base + m.Size) {
		t.Error("a page out of RAM is zero")
	}
}
