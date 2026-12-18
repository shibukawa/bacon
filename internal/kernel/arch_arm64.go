package kernel

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"

	"github.com/shibukawa/bacon/internal/vm"
)

// struct epoll_event is 16 bytes (naturally aligned) on arm64.
const (
	epollEventSize = 16
	epollDataOff   = 8
)

// archClone decodes clone(flags, newsp, parent_tid, tls, child_tid).
func (t *Thread) archClone(flags, newsp, ptid, tls, ctid uint64) uint64 {
	return t.sysClone(flags, newsp, ptid, tls, ctid)
}

// archSyscall handles system calls that only exist on this architecture.
func (t *Thread) archSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	return 0, false
}

// encodeStat lays out struct stat (asm-generic, 128 bytes).
func encodeStat(s Stat) []byte {
	b := make([]byte, 128)
	le := binary.LittleEndian
	le.PutUint64(b[0:], s.Dev)
	le.PutUint64(b[8:], s.Ino)
	le.PutUint32(b[16:], s.Mode)
	le.PutUint32(b[20:], s.Nlink)
	le.PutUint32(b[24:], s.UID)
	le.PutUint32(b[28:], s.GID)
	le.PutUint64(b[32:], s.Rdev)
	le.PutUint64(b[48:], uint64(s.Size))
	le.PutUint32(b[56:], uint32(s.Blksize))
	le.PutUint64(b[64:], uint64(s.Blocks))
	le.PutUint64(b[72:], uint64(s.Atime/1e9))
	le.PutUint64(b[80:], uint64(s.Atime%1e9))
	le.PutUint64(b[88:], uint64(s.Mtime/1e9))
	le.PutUint64(b[96:], uint64(s.Mtime%1e9))
	le.PutUint64(b[104:], uint64(s.Ctime/1e9))
	le.PutUint64(b[112:], uint64(s.Ctime%1e9))
	return b
}

func cpuinfo(m *vm.Machine) string {
	features := "fp asimd evtstrm aes pmull sha1 sha2 crc32 atomics fphp asimdhp cpuid asimdrdm lrcpc dcpop asimddp"
	if m != nil && m.Interpreted() {
		features = "fp asimd evtstrm crc32 atomics cpuid lrcpc dcpop"
	}
	var sb strings.Builder
	for i := 0; i < runtime.NumCPU(); i++ {
		fmt.Fprintf(&sb, "processor\t: %d\nBogoMIPS\t: 38.40\nFeatures\t: %s\nCPU implementer\t: 0x51\nCPU architecture: 8\nCPU variant\t: 0x0\nCPU part\t: 0x001\nCPU revision\t: 0\n\n", i, features)
	}
	return sb.String()
}

const (
	unameMachine = "aarch64"
	elfPlatform  = "aarch64"
)

// HWCAP bits advertised to the guest (conservative baseline ARMv8.2).
const (
	hwcapFP       = 1 << 0
	hwcapASIMD    = 1 << 1
	hwcapEVTSTRM  = 1 << 2
	hwcapAES      = 1 << 3
	hwcapPMULL    = 1 << 4
	hwcapSHA1     = 1 << 5
	hwcapSHA2     = 1 << 6
	hwcapCRC32    = 1 << 7
	hwcapATOMICS  = 1 << 8
	hwcapFPHP     = 1 << 9
	hwcapASIMDHP  = 1 << 10
	hwcapCPUID    = 1 << 11
	hwcapASIMDRDM = 1 << 12
	hwcapLRCPC    = 1 << 15
	hwcapDCPOP    = 1 << 16
	hwcapASIMDDP  = 1 << 20
)

const defaultHWCap = hwcapFP | hwcapASIMD | hwcapAES | hwcapPMULL | hwcapSHA1 | hwcapSHA2 |
	hwcapCRC32 | hwcapATOMICS | hwcapFPHP | hwcapASIMDHP | hwcapASIMDRDM | hwcapLRCPC | hwcapDCPOP | hwcapASIMDDP

// interpHWCap is what the interpreter (vm.Machine.Interpreted) executes:
// no cryptography, half precision, rounding doubling or dot products.
const interpHWCap = hwcapFP | hwcapASIMD | hwcapCRC32 | hwcapATOMICS | hwcapLRCPC | hwcapDCPOP

// hwcap is AT_HWCAP for programs of this kernel.
func (k *Kernel) hwcap() uint64 {
	if k.M != nil && k.M.Interpreted() {
		return interpHWCap
	}
	return defaultHWCap
}
