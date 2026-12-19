//go:build linux

package kvm

import "testing"

// TestSetTSCOffset sets a vCPU's TSC offset where the kernel can.
func TestSetTSCOffset(t *testing.T) {
	if !Present() {
		t.Skip("no KVM")
	}
	if Check(CapVCPUAttributes) == 0 {
		t.Skip("KVM_CAP_VCPU_ATTRIBUTES is absent")
	}
	vm, err := NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	c, err := vm.NewVCPU(0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetTSCOffset(0); err != nil {
		t.Fatal(err)
	}
}
