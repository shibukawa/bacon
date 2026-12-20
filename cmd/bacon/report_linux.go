package main

import (
	"bufio"
	"fmt"
	"os"
	"os/user"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func host(root string) hostReport {
	var h hostReport
	h.OS = osRelease()
	var u unix.Utsname
	if unix.Uname(&u) == nil {
		h.Kernel = unix.ByteSliceToString(u.Release[:]) + " " + unix.ByteSliceToString(u.Machine[:])
	}
	if b, err := os.ReadFile("/proc/version"); err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft") {
		h.OS += " (WSL)"
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		h.OS += " (in a container)"
	}

	cpu, flags := cpuInfo()
	h.CPU = cpu
	for _, f := range []string{"vmx", "svm", "avx", "avx2", "avx512f", "xsave"} {
		if flags[f] {
			h.CPUFlags = append(h.CPUFlags, f)
		}
	}
	// x86-64 shows a VM in the flags; arm64 does not.
	x86 := runtime.GOARCH == "amd64"
	if flags["hypervisor"] {
		h.Virtualized = "yes"
	} else if x86 && len(flags) > 0 {
		h.Virtualized = "no"
	}
	h.MemTotal, h.MemFree = memInfo()

	h.Hypervisor = append(h.Hypervisor, kv{"/dev/kvm", devKVM()})
	if x86 && !flags["vmx"] && !flags["svm"] && len(flags) > 0 {
		h.Hypervisor = append(h.Hypervisor, kv{"Virtualization", "the CPU shows neither vmx nor svm (off in the firmware, or a VM without nested virtualization)"})
	}
	for _, m := range []string{"kvm_intel", "kvm_amd"} {
		if b, err := os.ReadFile("/sys/module/" + m + "/parameters/nested"); err == nil {
			h.Hypervisor = append(h.Hypervisor, kv{m + " nested", strings.TrimSpace(string(b))})
		}
	}
	if b, err := os.ReadFile("/proc/sys/kernel/yama/ptrace_scope"); err == nil {
		h.Hypervisor = append(h.Hypervisor, kv{"ptrace_scope", strings.TrimSpace(string(b))})
	}
	if s := procStatus("Seccomp"); s != "" {
		h.Hypervisor = append(h.Hypervisor, kv{"Seccomp of bacon", s})
	}

	h.Components = append(h.Components, diskFree(root))
	var fs unix.Statfs_t
	shm := "not tmpfs"
	if err := unix.Statfs("/dev/shm", &fs); err != nil {
		shm = err.Error()
	} else if fs.Type == unix.TMPFS_MAGIC {
		shm = "tmpfs, " + gib(fs.Bavail*uint64(fs.Bsize)) + " free"
	}
	h.Components = append(h.Components, kv{"/dev/shm", shm})
	return h
}

func osRelease() string {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return "Linux"
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "PRETTY_NAME="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return "Linux"
}

// cpuInfo returns the CPU's model and the flags of its first processor.
func cpuInfo() (string, map[string]bool) {
	flags := map[string]bool{}
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return "", flags
	}
	defer f.Close()
	var model, impl, part string
	s := bufio.NewScanner(f)
	for s.Scan() {
		k, v, ok := strings.Cut(s.Text(), ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "model name":
			if model == "" {
				model = v
			}
		case "CPU implementer":
			impl = v
		case "CPU part":
			part = v
		case "flags", "Features":
			if len(flags) == 0 {
				for _, x := range strings.Fields(v) {
					flags[x] = true
				}
			}
		}
	}
	if model == "" && impl != "" {
		model = fmt.Sprintf("arm64, implementer %s, part %s", impl, part)
	}
	return model, flags
}

func memInfo() (total, avail uint64) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 2 {
			continue
		}
		n, _ := strconv.ParseUint(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			total = n << 10
		case "MemAvailable:":
			avail = n << 10
		}
	}
	return total, avail
}

// devKVM describes /dev/kvm: its owner and mode, and whether this user may
// open it. Why KVM cannot be used comes from the backends' row.
func devKVM() string {
	fi, err := os.Stat("/dev/kvm")
	if err != nil {
		return "does not exist"
	}
	st, _ := fi.Sys().(*syscall.Stat_t)
	if st == nil {
		return fi.Mode().String()
	}
	group := strconv.Itoa(int(st.Gid))
	if g, err := user.LookupGroupId(group); err == nil {
		group = g.Name
	}
	s := fmt.Sprintf("%s, group %s", fi.Mode().Perm(), group)
	gids, _ := os.Getgroups()
	member := os.Getegid() == int(st.Gid) || slices.Contains(gids, int(st.Gid))
	switch {
	case unix.Access("/dev/kvm", unix.R_OK|unix.W_OK) == nil:
		s += ", read-write for this user"
	case member:
		s += ", not writable although the user is in the group"
	default:
		s += ", not writable: the user is not in group " + group
	}
	return s
}

// procStatus returns a field of /proc/self/status.
func procStatus(key string) string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, key+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
