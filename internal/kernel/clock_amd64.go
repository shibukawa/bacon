//go:build windows

package kernel

import (
	"time"

	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vm"
)

// kclock on x86-64 reads the host's clocks in system calls; there is no
// vDSO yet (it would need the guest TSC's offset and frequency).
type kclock struct{}

func (kclock) mono() uint64 { return uint64(monotonicNow()) }
func (kclock) real() uint64 { return uint64(time.Now().UnixNano()) }

// sample is called after VM exits until calibrated() (nothing to do here).
func (kclock) sample(*vm.VCPU)  {}
func (kclock) calibrated() bool { return true }

// initArchPages allocates the shared signal return trampoline.
func (k *Kernel) initArchPages() error {
	pa, err := k.M.Mem.AllocPage()
	if err != nil {
		return err
	}
	copy(k.M.Mem.Page(pa), sigtrampCode())
	k.sigtramp = pa
	return nil
}

// mapSpecialPages maps the trampoline into a new address space and returns
// the vDSO address for AT_SYSINFO_EHDR (0: none).
func (k *Kernel) mapSpecialPages(as *mm.AddressSpace) (uint64, error) {
	return 0, as.MapFixedPage(as.TrampolineVA(), k.sigtramp, mm.PROT_READ|mm.PROT_EXEC, "[vdso]")
}

// sigreturnVA is the restorer for handlers installed without SA_RESTORER.
func (k *Kernel) sigreturnVA(as *mm.AddressSpace) uint64 { return as.TrampolineVA() }

// saveClock records the clock for a checkpoint.
func (k *Kernel) saveClock() ckClock { return ckClock{Sigtramp: k.sigtramp} }

// restoreClock continues a checkpointed clock.
func (k *Kernel) restoreClock(r ckClock) { k.sigtramp = r.Sigtramp }
