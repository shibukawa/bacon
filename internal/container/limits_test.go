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
