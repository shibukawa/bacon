// The program of TestDockerd: it starts a copy of itself as dockerd, in place
// of which bacon answers.
package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	time.AfterFunc(40*time.Second, func() { fail("timeout") })
	if filepath.Base(os.Args[0]) == "dockerd" {
		fmt.Println("the program itself")
		return
	}
	mounts()
	b, err := os.ReadFile("/proc/self/exe")
	check(err)
	check(os.MkdirAll("/bin", 0o755))
	check(os.WriteFile("/bin/dockerd", b, 0o755))
	out, err := exec.Command("/bin/dockerd", "--version").Output()
	check(err)
	if string(out) != "the program itself\n" {
		fail("--version: %q", out)
	}

	const sock = "/var/run/docker.sock"
	cmd := exec.Command("/bin/dockerd", "--dns", "1.1.1.1", "-H", "unix://"+sock, "--host=tcp://127.0.0.1:2375", "-p", "/run/d.pid")
	stderr, err := cmd.StderrPipe()
	check(err)
	check(cmd.Start())
	log := bufio.NewScanner(stderr)
	for log.Scan() && !strings.Contains(log.Text(), "completed initialization") {
	}
	go io.Copy(io.Discard, stderr)
	if pid, _ := os.ReadFile("/run/d.pid"); string(pid) != fmt.Sprint(cmd.Process.Pid) {
		fail("PID file: %q", pid)
	}
	if st, err := os.Stat(sock); err != nil || st.Mode() != os.ModeSocket|0o660 {
		fail("socket: %v %v", st, err)
	}
	for _, x := range [][3]string{{"unix", sock, "dockerd-api"}, {"tcp", "127.0.0.1:2375", "dockerd-api"}, {"tcp", "127.0.0.1:8080", "dockerd-port:0.0.0.0:8080"}} {
		c, err := net.Dial(x[0], x[1])
		check(err)
		_, err = c.Write([]byte("ping"))
		check(err)
		check(c.(interface{ CloseWrite() error }).CloseWrite())
		got, err := io.ReadAll(c)
		check(err)
		c.Close()
		if string(got) != x[2]+" ping" {
			fail("%s: %q", x[1], got)
		}
	}
	// Its address is in use now, and so is the PID file.
	if err := exec.Command("/bin/dockerd", "-H", "tcp://0.0.0.0:2375", "-p", "").Run(); err == nil || err.(*exec.ExitError).ExitCode() != 1 {
		fail("second one: %v", err)
	}
	check(cmd.Process.Signal(syscall.SIGHUP)) // reloads the configuration
	time.Sleep(50 * time.Millisecond)
	check(cmd.Process.Signal(syscall.SIGTERM))
	check(cmd.Wait())
	for _, p := range []string{sock, "/run/d.pid"} {
		if _, err := os.Stat(p); err == nil {
			fail("%s is left", p)
		}
	}
	if c, err := net.Dial("tcp", "127.0.0.1:8080"); err == nil {
		c.Close()
		fail("the published port is left")
	}
	fmt.Println("ok")
}

// mounts does what the scripts do that start dockerd in a container.
func mounts() {
	check(os.MkdirAll("/mnt/a b", 0o755))
	check(os.WriteFile("/mnt/a b/below", nil, 0o644))
	check(syscall.Mount("none", "/mnt/a b", "tmpfs", 0, "mode=750,uid=5"))
	st, err := os.Stat("/mnt/a b")
	check(err)
	if st.Mode().Perm() != 0o750 || st.Sys().(*syscall.Stat_t).Uid != 5 {
		fail("tmpfs: %v", st.Mode())
	}
	var up syscall.Stat_t
	check(syscall.Stat("/mnt", &up))
	if up.Dev == st.Sys().(*syscall.Stat_t).Dev {
		fail("the mount is on the same device")
	}
	if _, err := os.Stat("/mnt/a b/below"); err == nil {
		fail("the tmpfs is not empty")
	}
	check(os.WriteFile("/mnt/a b/x", []byte("x"), 0o644))
	if wd, err := os.ReadFile("/mnt/a b/../a b/x"); err != nil || string(wd) != "x" {
		fail("%q %v", wd, err)
	}
	for _, f := range []string{"/proc/mounts", "/proc/self/mountinfo"} {
		if b, _ := os.ReadFile(f); !strings.Contains(string(b), ` /mnt/a\040b `) {
			fail("%s: %s", f, b)
		}
	}
	check(syscall.Unmount("/mnt/a b", 0))
	if _, err := os.Stat("/mnt/a b/below"); err != nil {
		fail("after umount: %v", err)
	}
	if err := syscall.Unmount("/mnt/a b", 0); err != syscall.EINVAL {
		fail("second umount: %v", err)
	}
	check(syscall.Mount("", "/", "", syscall.MS_SHARED|syscall.MS_REC, ""))
	check(syscall.Mount("/mnt", "/tmp", "", syscall.MS_BIND, ""))
	if _, err := os.Stat("/tmp/a b/below"); err != nil {
		fail("bind: %v", err)
	}
	check(syscall.Unmount("/tmp", 0))
	if b, _ := os.ReadFile("/proc/mounts"); !strings.Contains(string(b), " /sys/fs/cgroup cgroup2 rw,") {
		fail("the cgroup is not writable: %s", b)
	}
	const group = "/sys/fs/cgroup/init"
	check(os.Mkdir(group, 0o755))
	check(os.WriteFile(group+"/cgroup.procs", []byte("1"), 0o644))
	check(os.WriteFile("/sys/fs/cgroup/cgroup.subtree_control", []byte("+cpu"), 0o644))
	if err := os.Mkdir(group, 0o755); !os.IsExist(err) {
		fail("same cgroup: %v", err)
	}
	if b, err := os.ReadFile(group + "/cgroup.procs"); err != nil || len(b) > 0 {
		fail("cgroup.procs of the new one: %q %v", b, err)
	}
	if b, err := os.ReadFile("/sys/fs/cgroup/cgroup.procs"); err != nil || len(b) == 0 {
		fail("cgroup.procs: %q %v", b, err)
	}
	check(syscall.Rmdir(group))
	if _, err := os.Stat(group); !os.IsNotExist(err) {
		fail("removed cgroup: %v", err)
	}
	check(syscall.Mount("none", "/tmp", "tmpfs", 0, "")) // stays to the end
}

func check(err error) {
	if err != nil {
		fail("%v", err)
	}
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
