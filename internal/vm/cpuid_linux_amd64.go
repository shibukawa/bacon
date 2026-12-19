package vm

import (
	"os"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/kvm"
)

// Without KVM, guest code runs in stub processes, where CPUID would tell the
// host's features: AVX-512 among them, whose registers bacon does not keep
// (signal frames, fork). Where the CPU can make CPUID fault (Intel since Ivy
// Bridge, recent AMD), the systrap stubs ask for that (ARCH_SET_CPUID), and
// bacon answers as the guest of KVM is answered: without AVX-512, AMX, AVX10
// and APX, and without AVX with Config.NoAVX.
//
// The leaves of XSAVE (0xD) stay the host's: XCR0 is the host's in a stub,
// so XSAVE writes all its components, and programs that save the state with
// it (the dynamic linker of glibc) need the sizes they really have.

const archSetCPUID = 0x1012

// CPUIDFaults reports whether CPUID can be made to fault, so that the
// stubs without KVM answer it as KVM does.
var CPUIDFaults = sync.OnceValue(func() bool {
	ok := make(chan bool)
	go func() {
		// On a thread of its own: if CPUID could not be turned back on,
		// the thread ends with the goroutine, locked.
		runtime.LockOSThread()
		if _, _, e := unix.RawSyscall(unix.SYS_ARCH_PRCTL, archSetCPUID, 0, 0); e != 0 {
			runtime.UnlockOSThread()
			ok <- false
			return
		}
		_, _, e := unix.RawSyscall(unix.SYS_ARCH_PRCTL, archSetCPUID, 1, 0)
		if e == 0 {
			runtime.UnlockOSThread()
		}
		ok <- true
	}()
	return <-ok
})

// TSCStable reports whether the host's TSC can keep time: it is invariant
// (CPUID 0x80000007 EDX bit 8: the same rate in every power state) and
// Linux keeps its own clocks by it, which it does only where the TSCs of
// all CPUs agree.
var TSCStable = sync.OnceValue(func() bool {
	if max, _, _, _ := hostCPUID(0x8000_0000, 0); max < 0x8000_0007 {
		return false
	}
	if _, _, _, d := hostCPUID(0x8000_0007, 0); d&(1<<8) == 0 {
		return false
	}
	b, err := os.ReadFile("/sys/devices/system/clocksource/clocksource0/current_clocksource")
	return err == nil && strings.TrimSpace(string(b)) == "tsc"
})

// guestCPUID is what CPUID leaf, sub returns to a guest whose AVX state is
// kept if avx.
func guestCPUID(leaf, sub uint32, avx bool) (a, b, c, d uint32) {
	e := kvm.CPUIDEntry{Function: leaf, Index: sub}
	e.EAX, e.EBX, e.ECX, e.EDX = hostCPUID(leaf, sub)
	if !hideVector(&e, avx) {
		return 0, 0, 0, 0
	}
	return e.EAX, e.EBX, e.ECX, e.EDX
}

// insnAt reports whether the instruction at va in the address space with
// root is code, the bytes want. The code may be in RAM or in the shared page
// cache, where the pages of files from the image are (seShared).
func insnAt(mem *PhysMem, root, va uint64, want ...byte) bool {
	for i, w := range want {
		at := va + uint64(i)
		pa, prot := seLookup(mem, root, at&^pageMask)
		if prot&unix.PROT_EXEC == 0 {
			return false
		}
		if _, shared := mem.sharedIndex(pa); !shared && (pa < mem.Base || pa >= mem.Base+mem.Size) {
			return false
		}
		if mem.Bytes(pa+at&pageMask, 1)[0] != w {
			return false
		}
	}
	return true
}
