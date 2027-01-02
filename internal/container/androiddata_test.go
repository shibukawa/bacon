package container

import (
	"strings"
	"testing"
	"time"
)

// TestAndroidDataStays: in an Android container, the tmpfs that Android's
// fstab mounts at /data is the directory of the writable layer, with the
// mode and owner of the mount's options: what is written there is still
// there after a stop and a start. Other tmpfs mounts stay tmpfs.
func TestAndroidDataStays(t *testing.T) {
	store, im := alpine(t)
	var out syncBuf
	c := start(t, store, Spec{Image: im, RAM: 256 << 20, Android: true, Privileged: true, Stdout: &out, Stderr: &out, Cmd: []string{"sleep", "600"}})
	const mount = `mkdir -p /data /other && mount -t tmpfs -o nodev,noatime,nosuid,mode=0771,uid=1000,gid=1000 tmpfs /data && mount -t tmpfs tmpfs /other && `
	if got := runPrivileged(t, c, mount+`echo kept > /data/f && echo gone > /other/f && stat -c '%a %u %g' /data && grep -c ' /data tmpfs ' /proc/mounts`); got != "771 1000 1000\n1" {
		t.Fatalf("first boot: %q (output %q)", got, out.String())
	}
	c.Release()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if got := runPrivileged(t, c, mount+`cat /data/f; ls /other | wc -l`); got != "kept\n0" {
		t.Errorf("after a stop: %q (output %q)", got, out.String())
	}
}

// runPrivileged runs a shell script in c with all capabilities, as Android's
// init has them.
func runPrivileged(t *testing.T, c *Container, script string) string {
	t.Helper()
	var out syncBuf
	p, _, err := c.Exec(ExecSpec{Argv: []string{"sh", "-c", script}, User: "0", Privileged: true, Stdout: &out, Stderr: &out})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out; output %q", out.String())
	}
	return strings.TrimSpace(out.String())
}
