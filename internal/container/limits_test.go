package container

import (
	"testing"
)

// TestDefaultShmSize checks that /dev/shm has 64 MiB without --shm-size, as
// in Docker: df, /proc/mounts and ENOSPC agree.
func TestDefaultShmSize(t *testing.T) {
	store, im := alpine(t)
	var out syncBuf
	c := start(t, store, Spec{Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "60"}})
	for _, tc := range []struct{ name, script, want string }{
		{"df", `df -k /dev/shm | awk 'NR==2 {print $2}'`, "65536"},
		{"mounts", `grep ' /dev/shm ' /proc/mounts | grep -o 'size=[0-9]*k'`, "size=65536k"},
		{"full", `dd if=/dev/zero of=/dev/shm/big bs=1M count=65 2>&1 | grep -o 'No space left on device' | head -1; rm /dev/shm/big`, "No space left on device"},
		{"fits", `dd if=/dev/zero of=/dev/shm/big bs=1M count=63 2>/dev/null && echo ok; rm /dev/shm/big`, "ok"},
	} {
		if got := run(t, c, "sh", "-c", tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestCheckpointLimits checks that a restored copy keeps the limits of its
// container: sizes of tmpfs and /dev/shm, counting the files that were
// there, the limit of processes, ulimits, the read-only root and cpu.max.
func TestCheckpointLimits(t *testing.T) {
	store, im := alpine(t)
	var out1, out2 syncBuf
	spec := Spec{
		Image: im, RAM: 256 << 20, Stdout: &out1, Stderr: &out1, Cmd: []string{"sleep", "600"},
		ReadOnly: true, Tmpfs: []Tmpfs{{Path: "/tmp", Size: 1 << 20}}, ShmSize: 2 << 20,
		Rlimits:   map[int][2]uint64{7: {1000, 2000}},
		PidsLimit: 12, CPUQuota: 50000, CPUPeriod: 100000, CpusetCpus: "0",
	}
	c := start(t, store, spec)
	if got := run(t, c, "sh", "-c", `dd if=/dev/zero of=/tmp/a bs=1024 count=512 2>/dev/null && dd if=/dev/zero of=/dev/shm/a bs=1024 count=1536 2>/dev/null && echo ok`); got != "ok" {
		t.Fatalf("filling the tmpfs: %q", got)
	}
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	for _, tc := range []struct{ name, script, want string }{
		{"tmpfs full", `dd if=/dev/zero of=/tmp/b bs=1024 count=1024 2>&1 | grep -o 'No space left on device' | head -1`, "No space left on device"},
		{"tmpfs df", `rm -f /tmp/b; df -k /tmp | awk 'NR==2 {print $2, $3}'`, "1024 512"},
		{"shm full", `dd if=/dev/zero of=/dev/shm/b bs=1024 count=1024 2>&1 | grep -o 'No space left on device' | head -1`, "No space left on device"},
		{"shm df", `rm -f /dev/shm/b; df -k /dev/shm | awk 'NR==2 {print $2, $3}'`, "2048 1536"},
		{"mounts", `grep -o ' /tmp tmpfs .*size=1024k' /proc/mounts | wc -l; grep -c '^overlay / overlay ro' /proc/mounts`, "1\n1"},
		{"read-only", `touch /x 2>&1; echo $?`, "touch: /x: Read-only file system\n1"},
		{"ulimit", `ulimit -n; ulimit -Hn`, "1000\n2000"},
		{"cpu.max", `cat /sys/fs/cgroup/cpu.max /sys/fs/cgroup/cpuset.cpus`, "50000 100000\n0"},
		{"pids.max", `cat /sys/fs/cgroup/pids.max`, "12"},
	} {
		if got := run(t, r, "sh", "-c", tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := run(t, r, "sh", "-c", `for i in $(seq 20); do sleep 2 & done 2>&1 | grep -c -i 'fork'; wait`); got == "0" {
		t.Errorf("20 processes started in the copy with a limit of 12")
	}
}
