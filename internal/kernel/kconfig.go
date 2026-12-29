package kernel

// The kernel's release and, for Android, its configuration (/proc/config.gz).
// Android checks at boot that the kernel is one its framework compatibility
// matrices name (5.15 or 6.1 for Android 14) and has the configuration they
// ask of it, and says the device has "an internal problem" otherwise. The
// kernel is none of them: it says it is 6.1, and has the configuration that
// the matrices of the image ask of a 6.1 kernel, as GKI kernels do.

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
)

const (
	kernelRelease  = "6.12.0-bacon"
	androidRelease = "6.1.57-bacon" // see kernelConfig; Android 15 and later's NetBpfLoad wants 6.1.57 or later
	androidKernel  = "6.1."         // the entries of the matrices it takes
)

// release is what uname(2) and /proc say the kernel is.
func (k *Kernel) release() string {
	if k.Android {
		return androidRelease
	}
	return kernelRelease
}

// matrixConfig is a <config> of a compatibility matrix.
type matrixConfig struct {
	Key   string `xml:"key"`
	Value struct {
		Type string `xml:"type,attr"`
		V    string `xml:",chardata"`
	} `xml:"value"`
}

// matrixKernel is a <kernel> of a compatibility matrix: what it asks if the
// configuration has the conditions.
type matrixKernel struct {
	Version    string         `xml:"version,attr"`
	Conditions []matrixConfig `xml:"conditions>config"`
	Configs    []matrixConfig `xml:"config"`
}

// kernelConfig is /proc/config.gz for Android: what the framework's
// compatibility matrices (/system/etc/vintf) ask of the kernel it says it is.
func (k *Kernel) kernelConfig() []byte {
	var matrices [][]byte
	for level := 1; level < 32; level++ {
		if b, err := k.readFile(fmt.Sprintf("/system/etc/vintf/compatibility_matrix.%d.xml", level)); err == nil {
			matrices = append(matrices, b)
		}
	}
	arch := "CONFIG_ARM64"
	if unameMachine == "x86_64" {
		arch = "CONFIG_X86_64"
	}
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	z.Write(configOf(matrices, arch))
	z.Close()
	return out.Bytes()
}

// configOf is the configuration (as .config has it) that the matrices ask of
// an androidKernel kernel for arch (its CONFIG_).
func configOf(matrices [][]byte, arch string) []byte {
	set := map[string]string{arch: "y", "CONFIG_64BIT": "y"}
	var kernels []matrixKernel
	for _, b := range matrices {
		var m struct {
			Kernels []matrixKernel `xml:"kernel"`
		}
		if xml.Unmarshal(b, &m) != nil {
			continue
		}
		for _, kn := range m.Kernels {
			if strings.HasPrefix(kn.Version, androidKernel) {
				kernels = append(kernels, kn)
			}
		}
	}
	// What a group asks counts once its conditions hold; it may make those
	// of another hold.
	done := make([]bool, len(kernels))
	for changed := true; changed; {
		changed = false
		for i, kn := range kernels {
			if done[i] {
				continue
			}
			holds := true
			for _, c := range kn.Conditions {
				if v, ok := set[c.Key]; !ok && c.Value.V != "n" || ok && v != configValue(c) {
					holds = false
				}
			}
			if !holds {
				continue
			}
			for _, c := range kn.Configs {
				set[c.Key] = configValue(c)
			}
			done[i], changed = true, true
		}
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var text bytes.Buffer
	for _, key := range keys {
		if v := set[key]; v == "n" {
			fmt.Fprintf(&text, "# %s is not set\n", key)
		} else {
			fmt.Fprintf(&text, "%s=%s\n", key, v)
		}
	}
	return text.Bytes()
}

// configValue is a value of the matrix as the configuration has it: the
// least of a range, a string quoted.
func configValue(c matrixConfig) string {
	v := strings.TrimSpace(c.Value.V)
	switch c.Value.Type {
	case "range":
		v, _, _ = strings.Cut(v, "-")
	case "string":
		if !strings.HasPrefix(v, `"`) {
			v = `"` + v + `"`
		}
	}
	return v
}

// kconfig is the kernel configuration that /proc/config.gz gives outside Android
// (CONFIG_IKCONFIG_PROC). It says what bacon implements, so that programs and
// test suites that read it (LTP, for one) take what is missing as not built
// rather than failing: no namespaces, no swap, no NUMA, no block devices, no
// keyrings, no AIO, no fanotify, no userfaultfd, no file handles.
const kconfig = `CONFIG_64BIT=y
CONFIG_MMU=y
CONFIG_SMP=y
CONFIG_PREEMPT_DYNAMIC=y
CONFIG_HZ=1000
CONFIG_HIGH_RES_TIMERS=y
CONFIG_NO_HZ_IDLE=y
CONFIG_POSIX_TIMERS=y
CONFIG_POSIX_CPU_TIMERS_TASK_WORK=y
CONFIG_MULTIUSER=y
CONFIG_SYSVIPC=y
CONFIG_SYSVIPC_SYSCTL=y
CONFIG_POSIX_MQUEUE=y
CONFIG_FUTEX=y
CONFIG_FUTEX_PI=y
CONFIG_EPOLL=y
CONFIG_SIGNALFD=y
CONFIG_TIMERFD=y
CONFIG_EVENTFD=y
CONFIG_AIO=y
CONFIG_SHMEM=y
CONFIG_MEMFD_CREATE=y
CONFIG_ADVISE_SYSCALLS=y
CONFIG_MEMBARRIER=y
# CONFIG_RSEQ is not set
CONFIG_KCMP=y
CONFIG_CROSS_MEMORY_ATTACH=y
CONFIG_SECCOMP=y
CONFIG_SECCOMP_FILTER=y
CONFIG_BINFMT_ELF=y
CONFIG_BINFMT_SCRIPT=y
CONFIG_COREDUMP=y
CONFIG_PROC_FS=y
CONFIG_PROC_SYSCTL=y
CONFIG_IKCONFIG=y
CONFIG_IKCONFIG_PROC=y
CONFIG_SYSFS=y
CONFIG_TMPFS=y
CONFIG_TMPFS_XATTR=y
CONFIG_DEVTMPFS=y
CONFIG_OVERLAY_FS=y
CONFIG_INOTIFY_USER=y
CONFIG_FILE_LOCKING=y
CONFIG_CGROUPS=y
CONFIG_NET=y
CONFIG_INET=y
CONFIG_IPV6=y
CONFIG_UNIX=y
# CONFIG_PACKET is not set
CONFIG_UNIX98_PTYS=y
CONFIG_TTY=y
# CONFIG_FUSE_FS is not set
# CONFIG_NAMESPACES is not set
# CONFIG_USER_NS is not set
# CONFIG_PID_NS is not set
# CONFIG_NET_NS is not set
# CONFIG_TIME_NS is not set
# CONFIG_UTS_NS is not set
# CONFIG_IPC_NS is not set
# CONFIG_CHECKPOINT_RESTORE is not set
# CONFIG_SWAP is not set
# CONFIG_NUMA is not set
# CONFIG_BLOCK is not set
# CONFIG_BLK_DEV_LOOP is not set
# CONFIG_KEYS is not set
# CONFIG_IO_URING is not set
# CONFIG_FANOTIFY is not set
# CONFIG_DNOTIFY is not set
# CONFIG_USERFAULTFD is not set
# CONFIG_FHANDLE is not set
# CONFIG_BPF_SYSCALL is not set
# CONFIG_PERF_EVENTS is not set
# CONFIG_QUOTA is not set
# CONFIG_MANDATORY_FILE_LOCKING is not set
# CONFIG_MODULES is not set
# CONFIG_KASAN is not set
# CONFIG_PROVE_LOCKING is not set
`

var kconfigGz = sync.OnceValue(func() []byte {
	arch := "CONFIG_ARM64=y\n"
	if runtime.GOARCH == "amd64" {
		arch = "CONFIG_X86_64=y\nCONFIG_X86=y\n"
	}
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(arch + kconfig))
	w.Close()
	return b.Bytes()
})
