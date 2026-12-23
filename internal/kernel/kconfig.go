package kernel

import (
	"bytes"
	"compress/gzip"
	"runtime"
	"sync"
)

// kconfig is the kernel configuration that /proc/config.gz gives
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
