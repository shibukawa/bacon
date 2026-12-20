package whp

import "testing"

// Registers are read and written at each system call: without an allocation
// for the values, or for the caller's names.
func TestRegsAllocs(t *testing.T) {
	if !Present() {
		t.Skip("needs the Windows Hypervisor Platform")
	}
	p, err := NewPartition(1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var got [2]uint64
	n := testing.AllocsPerRun(1000, func() {
		if err := p.SetRegs(0, []Reg{Xn(3), Xn(4)}, []uint64{33, 44}); err != nil {
			t.Fatal(err)
		}
		if err := p.GetRegs(0, []Reg{Xn(4), Xn(3)}, got[:]); err != nil {
			t.Fatal(err)
		}
	})
	if got != [2]uint64{44, 33} {
		t.Errorf("read %v", got)
	}
	if n > 2 { // the arguments of the two LazyProc.Call
		t.Errorf("%v allocations", n)
	}
	t.Log(n, "allocations")
}
