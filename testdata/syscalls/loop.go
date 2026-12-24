package main

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Checks of a privileged container: loop devices, tmpfs sizes and read-only
// remounts.
func init() { checks["loop"] = checkLoop }

func checkLoop() {
	ctl, err := unix.Open("/dev/loop-control", unix.O_RDWR, 0)
	must(err)
	n, err := unix.IoctlRetInt(ctl, unix.LOOP_CTL_GET_FREE)
	check(err == nil && n == 0, "LOOP_CTL_GET_FREE: %d %v", n, err)
	unix.Close(ctl)

	const img = "/loop.img"
	must(os.WriteFile(img, make([]byte, 1<<20), 0o644))
	back, err := unix.Open(img, unix.O_RDWR, 0)
	must(err)
	dev, err := unix.Open("/dev/loop0", unix.O_RDWR, 0)
	must(err)
	var st unix.Stat_t
	must(unix.Fstat(dev, &st))
	check(st.Mode&unix.S_IFMT == unix.S_IFBLK && unix.Major(st.Rdev) == 7, "/dev/loop0: mode %o rdev %x", st.Mode, st.Rdev)
	_, err = unix.Pread(dev, make([]byte, 1), 0)
	check(err == unix.ENXIO, "read of a free loop device: %v", err)
	must(unix.IoctlSetInt(dev, unix.LOOP_SET_FD, back))
	check(unix.IoctlSetInt(dev, unix.LOOP_SET_FD, back) == unix.EBUSY, "LOOP_SET_FD twice")
	info := unix.LoopInfo64{Offset: 4096}
	must(unix.IoctlLoopSetStatus64(dev, &info))
	var size uint64
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(dev), unix.BLKGETSIZE64, uintptr(unsafe.Pointer(&size)))
	check(e == 0 && size == 1<<20-4096, "BLKGETSIZE64: %d %v", size, e)
	_, err = unix.Pwrite(dev, []byte("loop"), 512)
	must(err)
	b := make([]byte, 4)
	unix.Pread(back, b, 4096+512)
	check(string(b) == "loop", "write through the loop device: %q", b)
	_, err = unix.Pwrite(dev, []byte("x"), int64(size))
	check(err == unix.ENOSPC, "write past the end: %v", err)
	got, err := unix.IoctlLoopGetStatus64(dev)
	check(err == nil && got.Offset == 4096 && got.Number == 0, "LOOP_GET_STATUS64: %+v %v", got, err)
	bf, _ := os.ReadFile("/sys/block/loop0/loop/backing_file")
	check(string(bf) == img+"\n", "backing_file: %q", bf)
	must(unix.IoctlSetInt(dev, unix.LOOP_CLR_FD, 0))
	check(unix.IoctlSetInt(dev, unix.LOOP_CLR_FD, 0) == unix.ENXIO, "LOOP_CLR_FD of a free device")
	unix.Close(dev)
	unix.Close(back)

	// tmpfs: size= is what statfs reports; remount,ro and back.
	const mnt = "/mnt-tmpfs"
	must(os.MkdirAll(mnt, 0o755))
	must(unix.Mount("tmpfs", mnt, "tmpfs", 0, "size=16m"))
	var fs unix.Statfs_t
	must(unix.Statfs(mnt, &fs))
	check(fs.Blocks*uint64(fs.Bsize) == 16<<20, "tmpfs size=16m: %d blocks of %d", fs.Blocks, fs.Bsize)
	must(os.WriteFile(mnt+"/f", []byte("x"), 0o644))
	must(unix.Mount("", mnt, "", unix.MS_REMOUNT|unix.MS_RDONLY, ""))
	check(os.WriteFile(mnt+"/g", nil, 0o644) != nil, "file made on a tmpfs remounted read-only")
	check(unix.Chown(mnt+"/f", 1, 1) == unix.EROFS, "chown on a read-only tmpfs")
	check(unix.Chmod(mnt+"/f", 0o600) == unix.EROFS, "chmod on a read-only tmpfs")
	must(unix.Mount("", mnt, "", unix.MS_REMOUNT, ""))
	check(os.WriteFile(mnt+"/g", nil, 0o644) == nil, "file made after remounting read-write")
	must(unix.Unmount(mnt, 0))

	checkBind()
}

// checkBind checks mount --bind and --move.
func checkBind() {
	must(os.MkdirAll("/bsrc/sub", 0o755))
	must(os.MkdirAll("/bdst", 0o755))
	must(os.WriteFile("/bsrc/sub/f", []byte("src"), 0o644))
	must(unix.Mount("/bsrc", "/bdst", "", unix.MS_BIND, ""))
	b, err := os.ReadFile("/bdst/sub/f")
	check(err == nil && string(b) == "src", "read through a bind mount: %q %v", b, err)
	must(os.WriteFile("/bdst/new", []byte("dst"), 0o644))
	b, _ = os.ReadFile("/bsrc/new")
	check(string(b) == "dst", "written through a bind mount: %q", b)
	var st, st2 unix.Stat_t
	must(unix.Stat("/bdst/sub/..", &st))
	must(unix.Stat("/bdst", &st2))
	check(st.Ino == st2.Ino, "/bdst/sub/.. is /bdst")
	must(unix.Stat("/bdst/..", &st))
	must(unix.Stat("/", &st2))
	check(st.Ino == st2.Ino, "/bdst/.. is /, not the parent of /bsrc")
	m, _ := os.ReadFile("/proc/mounts")
	check(strings.Contains(string(m), " /bdst "), "/proc/mounts has /bdst")
	check(unix.Unmount("/bsrc", 0) == unix.EINVAL, "umount of the source, which is no mount")
	check(unix.Mount("", "/bdst", "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY, "") == unix.EPERM, "remount,bind,ro is refused, not ignored")
	check(unix.Mount("/bsrc/sub/f", "/bdst", "", unix.MS_BIND, "") == unix.ENOTDIR, "bind of a file on a directory")

	// --move, then umount at the new place.
	must(os.MkdirAll("/bmoved", 0o755))
	must(unix.Mount("/bdst", "/bmoved", "", unix.MS_MOVE, ""))
	_, err = os.Stat("/bdst/new")
	check(os.IsNotExist(err), "/bdst after --move: %v", err)
	_, err = os.Stat("/bmoved/new")
	check(err == nil, "/bmoved after --move: %v", err)
	must(unix.Unmount("/bmoved", 0))
	_, err = os.Stat("/bmoved/new")
	check(os.IsNotExist(err), "/bmoved after umount: %v", err)

	// A file on a file, and a directory on itself.
	must(os.WriteFile("/bfile", []byte("old"), 0o644))
	must(unix.Mount("/bsrc/sub/f", "/bfile", "", unix.MS_BIND, ""))
	b, _ = os.ReadFile("/bfile")
	check(string(b) == "src", "file bind: %q", b)
	must(unix.Unmount("/bfile", 0))
	b, _ = os.ReadFile("/bfile")
	check(string(b) == "old", "after umount of a file bind: %q", b)
	must(unix.Mount("/bsrc", "/bsrc", "", unix.MS_BIND, ""))
	_, err = os.Stat("/bsrc/sub/f")
	check(err == nil, "directory bound on itself: %v", err)
	must(unix.Unmount("/bsrc", 0))
	check(unix.Unmount("/bsrc", 0) == unix.EINVAL, "second umount")
}
