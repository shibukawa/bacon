package main

import (
	"golang.org/x/sys/unix"
)

func init() { checks["seals"] = checkSeals }

// checkSeals checks the seals of memfds, as Linux has them: Chrome seals its
// read-only shared memory with F_SEAL_FUTURE_WRITE and checks that
// F_GET_SEALS says so.
func checkSeals() {
	seals := func(fd int) int {
		s, err := unix.FcntlInt(uintptr(fd), unix.F_GET_SEALS, 0)
		check(err == nil, "F_GET_SEALS: %v", err)
		return s
	}
	add := func(fd, s int) error {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, s)
		return err
	}

	// Without MFD_ALLOW_SEALING a memfd is sealed against seals.
	fd, err := unix.MemfdCreate("plain", unix.MFD_CLOEXEC)
	must(err)
	check(seals(fd) == unix.F_SEAL_SEAL, "a memfd without MFD_ALLOW_SEALING has seals %#x", seals(fd))
	check(add(fd, unix.F_SEAL_WRITE) == unix.EPERM, "F_ADD_SEALS without MFD_ALLOW_SEALING: not EPERM")
	unix.Close(fd)

	// Chrome's read-only region.
	fd, err = unix.MemfdCreate("region", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	must(err)
	check(seals(fd) == 0, "a new memfd has seals %#x", seals(fd))
	must(unix.Ftruncate(fd, 4096))
	check(add(fd, unix.F_SEAL_SHRINK|unix.F_SEAL_GROW) == nil, "F_ADD_SEALS shrink|grow")
	w, err := unix.Mmap(fd, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(err)
	w[0] = 1
	check(add(fd, unix.F_SEAL_FUTURE_WRITE) == nil, "F_ADD_SEALS future write")
	want := unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_FUTURE_WRITE
	check(seals(fd) == want, "seals %#x, want %#x", seals(fd), want)
	dup, err := unix.Dup(fd)
	must(err)
	check(seals(dup) == want, "a duplicate's seals %#x", seals(dup))
	w[0] = 2 // a mapping made before stays writable
	check(w[0] == 2, "the mapping before the seal is not writable")

	_, err = unix.Pwrite(fd, []byte{3}, 0)
	check(err == unix.EPERM, "write under F_SEAL_FUTURE_WRITE: %v, want EPERM", err)
	_, err = unix.Mmap(fd, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	check(err == unix.EPERM, "a writable shared mapping under F_SEAL_FUTURE_WRITE: %v, want EPERM", err)
	r, err := unix.Mmap(fd, 0, 4096, unix.PROT_READ, unix.MAP_SHARED)
	check(err == nil, "a read-only shared mapping: %v", err)
	if err == nil {
		check(r[0] == 2, "the read-only mapping reads %d", r[0])
		check(unix.Mprotect(r, unix.PROT_READ|unix.PROT_WRITE) == unix.EACCES, "mprotect of the read-only mapping to writable: not EACCES")
	}
	p, err := unix.Mmap(fd, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE)
	check(err == nil, "a private writable mapping: %v", err)
	if err == nil {
		p[0] = 9 // copy on write: the file keeps 2
		check(r == nil || r[0] == 2, "a private mapping wrote through")
	}
	check(unix.Ftruncate(fd, 8192) == unix.EPERM, "growing under F_SEAL_GROW: not EPERM")
	check(unix.Ftruncate(fd, 0) == unix.EPERM, "shrinking under F_SEAL_SHRINK: not EPERM")
	check(unix.Fallocate(fd, 0, 0, 8192) == unix.EPERM, "fallocate past the end under F_SEAL_GROW: not EPERM")
	check(unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 0, 4096) == unix.EPERM, "punching a hole under F_SEAL_FUTURE_WRITE: not EPERM")

	check(add(fd, unix.F_SEAL_SEAL) == nil, "F_ADD_SEALS seal")
	check(add(fd, unix.F_SEAL_WRITE) == unix.EPERM, "F_ADD_SEALS after F_SEAL_SEAL: not EPERM")
	check(add(fd, 0x1000) == unix.EINVAL, "F_ADD_SEALS of an unknown seal after F_SEAL_SEAL: not EINVAL (checked first)")

	// Only memfds take seals.
	pipe := make([]int, 2)
	must(unix.Pipe2(pipe, unix.O_CLOEXEC))
	_, err = unix.FcntlInt(uintptr(pipe[0]), unix.F_GET_SEALS, 0)
	check(err == unix.EINVAL, "F_GET_SEALS of a pipe: %v, want EINVAL", err)
	unix.Close(pipe[0])
	unix.Close(pipe[1])

	// A read-only descriptor of a memfd takes no seals.
	fd2, err := unix.MemfdCreate("ro", unix.MFD_ALLOW_SEALING)
	must(err)
	ro, err := unix.Open("/proc/self/fd/"+itoa(fd2), unix.O_RDONLY, 0)
	must(err)
	check(add(ro, unix.F_SEAL_GROW) == unix.EPERM, "F_ADD_SEALS through a read-only descriptor: not EPERM")
	check(add(fd2, 0x1000) == unix.EINVAL, "F_ADD_SEALS of an unknown seal: not EINVAL")

	// MFD_NOEXEC_SEAL: no execute bits, and F_SEAL_EXEC.
	fd3, err := unix.MemfdCreate("noexec", unix.MFD_NOEXEC_SEAL)
	if err != unix.EINVAL { // kernels before 6.3
		must(err)
		check(seals(fd3)&unix.F_SEAL_EXEC != 0, "MFD_NOEXEC_SEAL: seals %#x", seals(fd3))
		var st unix.Stat_t
		must(unix.Fstat(fd3, &st))
		check(st.Mode&0o111 == 0, "MFD_NOEXEC_SEAL: mode %o", st.Mode&0o777)
	}
	_, err = unix.MemfdCreate("both", unix.MFD_NOEXEC_SEAL|unix.MFD_EXEC)
	check(err == unix.EINVAL, "MFD_NOEXEC_SEAL|MFD_EXEC: %v, want EINVAL", err)

	// Chrome's mojo finds out whether the kernel has memfd_create and
	// eventfd2 by bad flags, which must be EINVAL.
	_, err = unix.MemfdCreate("", -1)
	check(err == unix.EINVAL, "memfd_create with flags ~0: %v, want EINVAL", err)
	_, _, e := unix.Syscall(unix.SYS_EVENTFD2, 0, 0xffffffff, 0)
	check(e == unix.EINVAL, "eventfd2 with flags ~0: %v, want EINVAL", e)
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK|unix.EFD_SEMAPHORE)
	check(err == nil, "eventfd2 with all its flags: %v", err)
	unix.Close(efd)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
