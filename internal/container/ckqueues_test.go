package container

import (
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/kernel"
)

// TestCheckpointQueues runs testdata/ckqueues in a copy of a container:
// message queues, SOCK_SEQPACKET records, multicast memberships and the
// cgroup's CPU limit survive a checkpoint.
func TestCheckpointQueues(t *testing.T) {
	g := guestImage(t, "ckqueues")
	store, im := g.store, g.im
	var out1, out2 syncBuf
	spec := Spec{Image: im, Cmd: []string{"/ckqueues"}, RAM: 256 << 20, Stdout: &out1, Stderr: &out1,
		Limits: kernel.Limits{CPUQuota: 200000, CPUPeriod: 100000}}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	if err := c.Start(); err != nil {
		c.Close()
		t.Fatal(err)
	}
	for start := time.Now(); !strings.Contains(out1.String(), "ready"); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			c.Close()
			t.Fatalf("not ready: %q", out1.String())
		}
	}
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	c.Close()
	if err != nil {
		t.Fatal(err)
	}
	// The copy has the limits of its spec, the same here.
	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	if code := r.Wait(); code != 0 || out2.String() != "ok\n" {
		t.Fatalf("the copy: exit code %d, output %q", code, out2.String())
	}
}
