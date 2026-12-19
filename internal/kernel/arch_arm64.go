package kernel

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/cpu"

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
	var sb strings.Builder
	// What Linux names them, in the order of the bits.
	names := [...]string{"fp", "asimd", "evtstrm", "aes", "pmull", "sha1", "sha2", "crc32", "atomics",
		"fphp", "asimdhp", "cpuid", "asimdrdm", "jscvt", "fcma", "lrcpc", "dcpop", "sha3", "sm3", "sm4", "asimddp"}
	caps := hwcap() | hwcapEVTSTRM | hwcapCPUID
	var features []string
	for i, name := range names {
		if caps>>i&1 != 0 {
			features = append(features, name)
		}
	}
	for i := 0; i < runtime.NumCPU(); i++ {
		fmt.Fprintf(&sb, "processor\t: %d\nBogoMIPS\t: 38.40\nFeatures\t: %s\nCPU implementer\t: 0x51\nCPU architecture: 8\nCPU variant\t: 0x0\nCPU part\t: 0x001\nCPU revision\t: 0\n\n", i, strings.Join(features, " "))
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

// hwcap is AT_HWCAP for programs. The interpreter, which also helps where
// guest code runs in a stub process, executes all of defaultHWCap.
func (k *Kernel) hwcap() uint64 { return hwcap() }

var hwcap = sync.OnceValue(func() uint64 {
	caps := uint64(defaultHWCap)
	if runtime.GOOS != "linux" || vm.UseInterpreter() {
		// Every Mac, and every machine that Windows 11 supports, has them.
		return caps
	}
	// The stub's processor may be an older one: a Raspberry Pi 4 has no
	// cryptography and no atomics.
	for _, f := range []struct {
		bit uint64
		has bool
	}{
		{hwcapAES, cpu.ARM64.HasAES},
		{hwcapPMULL, cpu.ARM64.HasPMULL},
		{hwcapSHA1, cpu.ARM64.HasSHA1},
		{hwcapSHA2, cpu.ARM64.HasSHA2},
		{hwcapCRC32, cpu.ARM64.HasCRC32},
		{hwcapATOMICS, cpu.ARM64.HasATOMICS},
		{hwcapFPHP, cpu.ARM64.HasFPHP},
		{hwcapASIMDHP, cpu.ARM64.HasASIMDHP},
		{hwcapASIMDRDM, cpu.ARM64.HasASIMDRDM},
		{hwcapLRCPC, cpu.ARM64.HasLRCPC},
		{hwcapDCPOP, cpu.ARM64.HasDCPOP},
		{hwcapASIMDDP, cpu.ARM64.HasASIMDDP},
	} {
		if !f.has {
			caps &^= f.bit
		}
	}
	return caps
})

// auditArch is AUDIT_ARCH_*, as seccomp filters see it.
const auditArch = 0xC00000B7

// syscallLen is the length of the instruction that makes a system call.
const syscallLen = 4

// syscallRollback is what the register of the result holds if a system call
// is undone: a call leaves x0, its first argument.
func syscallRollback(nr uint64, args [6]uint64) uint64 { return args[0] }
