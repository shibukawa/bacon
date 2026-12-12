//go:build windows

package container

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/tct/internal/image"
	"github.com/shibukawa/tct/internal/vfs"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testID() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// counter reads /tmp/n of a container.
func counter(t *testing.T, c *Container) int {
	t.Helper()
	w := vfs.Walker{Root: c.Root}
	n, err := w.Lookup(c.Root, "/tmp/n", true)
	if err != nil {
		t.Fatalf("/tmp/n: %v", err)
	}
	b := make([]byte, 32)
	k, _ := n.Contents().ReadAt(b, 0)
	v, err := strconv.Atoi(strings.TrimSpace(string(b[:k])))
	if err != nil {
		t.Fatalf("/tmp/n = %q", b[:k])
	}
	return v
}

// TestCheckpointRestore checkpoints a running container, stops it and
// restores the copy in the same process (one partition at a time).
func TestCheckpointRestore(t *testing.T) {
	for _, memfs := range []bool{true, false} {
		t.Run(map[bool]string{true: "memfs", false: "disk"}[memfs], func(t *testing.T) { checkpointRestore(t, memfs) })
	}
}

func checkpointRestore(t *testing.T, memfs bool) {
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		t.Skip(err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		t.Skip("needs the alpine image:", err)
	}
	var out1, out2 syncBuf
	spec := Spec{
		Image: im, RAM: 256 << 20, MemFS: memfs, Stdout: &out1, Stderr: &out1,
		Cmd: []string{"sh", "-c", `i=0; while :; do i=$((i+1)); echo $i > /tmp/n; echo "n=$i"; sleep 0.05; done`},
	}
	id := testID()
	c, err := Create(store, id, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	if err := c.Start(); err != nil {
		c.Close()
		t.Skip("cannot start a container here:", err)
	}
	time.Sleep(time.Second)
	nid := testID()
	if err := c.Checkpoint(store, nid); err != nil {
		c.Close()
		t.Fatal(err)
	}
	fi, _ := os.Stat(CheckpointPath(store, nid))
	before := counter(t, c)
	c.Close()
	t.Logf("checkpoint at n=%d (%d KiB), source output %d bytes", before, fi.Size()>>10, len(out1.String()))

	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(store, nid, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	time.Sleep(time.Second)
	after := counter(t, r)
	if after <= before-1 {
		t.Fatalf("copy did not continue: n=%d after restore, %d at checkpoint", after, before)
	}
	o := out2.String()
	if !strings.Contains(o, "n=") {
		t.Fatalf("no output from the copy: %q", o)
	}
	first := strings.SplitN(o, "\n", 2)[0]
	t.Logf("copy continued: first line %q, n=%d after 1s", first, after)
	if n, _ := strconv.Atoi(strings.TrimPrefix(first, "n=")); n < before-2 || n > before+3 {
		t.Fatalf("copy started at %s, checkpoint was at n=%d", first, before)
	}
}

// run executes a command in c and returns its output.
func run(t *testing.T, c *Container, argv ...string) string {
	t.Helper()
	var out syncBuf
	p, _, err := c.Exec(ExecSpec{Argv: argv, Stdout: &out, Stderr: &out})
	if err != nil {
		t.Fatalf("exec %v: %v", argv, err)
	}
	select {
	case <-p.Done:
	case <-time.After(20 * time.Second):
		t.Fatalf("exec %v: timed out; output %q", argv, out.String())
	}
	return strings.TrimSpace(out.String())
}

// TestCheckpointRedis checkpoints a redis server with data.
func TestCheckpointRedis(t *testing.T) {
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		t.Skip(err)
	}
	im, err := store.Lookup("redis:alpine")
	if err != nil {
		t.Skip("needs the redis:alpine image:", err)
	}
	var out syncBuf
	spec := Spec{Image: im, RAM: 512 << 20, MemFS: true, Stdout: &out, Stderr: &out, Publish: map[uint16]string{6379: "127.0.0.1:0"}}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	if err := c.Start(); err != nil {
		c.Close()
		t.Skip("cannot start a container here:", err)
	}
	defer c.Close()
	time.Sleep(time.Second)
	if got := run(t, c, "redis-cli", "set", "seed", "hello"); got != "OK" {
		t.Fatalf("set: %q (log %q)", got, out.String())
	}
	nid := testID()
	start := time.Now()
	if err := c.Checkpoint(store, nid); err != nil {
		t.Fatal(err)
	}
	t.Logf("checkpoint took %v", time.Since(start))
	if got := run(t, c, "redis-cli", "ping"); got != "PONG" {
		t.Fatalf("source after checkpoint: %q", got)
	}
	run(t, c, "redis-cli", "set", "seed", "changed")
	c.Close()

	spec.Stdout, spec.Stderr = &out, &out
	start = time.Now()
	r, err := Restore(store, nid, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("restore took %v", time.Since(start))
	defer r.Remove()
	defer r.Close()
	if got := run(t, r, "redis-cli", "get", "seed"); got != "hello" {
		t.Fatalf("copy: get seed = %q", got)
	}
}
