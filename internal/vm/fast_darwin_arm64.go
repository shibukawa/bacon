package vm

// The fast path of system calls on Hypervisor.framework: the EL1 vectors
// answer getpid() and its kin, set_tid_address and rt_sigprocmask without
// leaving the VM (arm64/fast.go). The area is in the vCPU's scratch page,
// which only EL1 can reach. The host's side is fast.go's, shared with KVM.
//
// A cancel (hv_vcpus_exit) that stops the vCPU in the fast path would be
// lost if the run went on: the fast path returns to EL0 and does not leave.
// Run then makes an IRQ pending (hvKick), which the vCPU takes as soon as
// it is back at EL0, at the lower-EL IRQ vector, whose hvc leaves.
//
// The interpreter and the stub backend do not run the vectors and have no
// fast path.

import (
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/hvf"
)

// The area's layout is fast.go's.
var _ = [1]struct{}{}[(arm64.FastEnabled-fastEnabled)|(arm64.FastPID-fastPID)|(arm64.FastTID-fastTID)|
	(arm64.FastUID-fastUID)|(arm64.FastEUID-fastEUID)|(arm64.FastGID-fastGID)|(arm64.FastEGID-fastEGID)|
	(arm64.FastMask-fastMask)|(arm64.FastPending-fastPending)|(arm64.FastTIDAddr-fastTIDAddr)|(arm64.FastTIDSet-fastTIDSet)]

const (
	sctlrSPAN = 1 << 23 // PSTATE.PAN unchanged on exceptions to EL1
	mmfr1PAN  = 0xF << 20
)

// fastInit points the vCPU at its area, which it clears: the scratch page
// may hold another thread's, or a checkpoint's. The first vCPU of the
// machine also finds out whether the CPU has PAN: then exceptions to EL1
// set PSTATE.PAN, so that the EL1 code cannot touch user memory but with
// LDTR and STTR (which the fast path uses) by mistake.
func (v *VCPU) fastInit() error {
	m := v.m
	if !m.fastPath || v.ip != nil {
		return nil
	}
	v.fast.b = v.scratch[arm64.FastOff : arm64.FastOff+arm64.FastSize]
	clear(v.fast.b)
	var err error
	m.pan.Do(func() {
		var id [1]uint64
		if err = v.c.GetRegs([]hvf.Reg{hvf.IdAa64Mmfr1El1}, id[:]); err == nil && id[0]&mmfr1PAN != 0 {
			m.sctlr = arm64.SCTLR &^ sctlrSPAN
		}
	})
	return err
}

// Fast returns the vCPU's area for the fast path, or nil.
func (v *VCPU) Fast() *Fast {
	if v.fast.b == nil || v.ip != nil {
		return nil
	}
	return &v.fast
}

// hvKick reports whether the fast path may return to EL0 from where the
// run was canceled (see above).
func (v *VCPU) hvKick() bool { return v.fast.b != nil && v.ip == nil }
