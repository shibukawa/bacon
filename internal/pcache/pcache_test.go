//go:build windows

package pcache

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
)

func fill(b byte) func([]byte) {
	return func(p []byte) {
		for i := range p {
			p[i] = b
		}
	}
}

// TestCrossProcess loads pages in a child process and finds them here.
func TestCrossProcess(t *testing.T) {
	root := os.Getenv("PCACHE_ROOT")
	if root == "" {
		root = t.TempDir()
	}
	c, err := Open(root, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PCACHE_CHILD") != "" {
		for i := 0; i < 10; i++ {
			if _, ok := c.Get(Key{Layer: 1, Off: uint64(i) * 4096, N: 100}, fill(byte(i+1))); !ok {
				t.Fatal("child Get failed")
			}
		}
		// Keep them pinned until the parent has looked.
		os.Stdout.WriteString("ready\n")
		var b [1]byte
		os.Stdin.Read(b[:])
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestCrossProcess$")
	cmd.Env = append(os.Environ(), "PCACHE_CHILD=1", "PCACHE_ROOT="+root)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 6)
	if _, err := out.Read(buf); err != nil || string(buf) != "ready\n" {
		t.Fatalf("child: %q %v", buf, err)
	}
	loads := 0
	for i := 0; i < 10; i++ {
		idx, ok := c.Get(Key{Layer: 1, Off: uint64(i) * 4096, N: 100}, func(p []byte) { loads++ })
		if !ok {
			t.Fatal("Get failed")
		}
		p := c.Page(idx)
		if p[0] != byte(i+1) || p[99] != byte(i+1) || p[100] != 0 {
			t.Fatalf("page %d: %d %d %d", i, p[0], p[99], p[100])
		}
		c.Unref(idx)
	}
	if loads != 0 {
		t.Fatalf("%d pages loaded again", loads)
	}
	pinned, filled := c.Usage()
	t.Logf("pinned %d filled %d", pinned, filled)
	in.Close()
	cmd.Wait()
}

// TestEvictionAndReap fills the cache, checks pinned pages survive and the
// pins of a dead process are cleared.
func TestEvictionAndReap(t *testing.T) {
	c, err := Open(t.TempDir(), 512*4096)
	if err != nil {
		t.Fatal(err)
	}
	var keep []uint32
	for i := 0; i < 100; i++ {
		idx, _ := c.Get(Key{Layer: 2, Off: uint64(i), N: 1}, fill(7))
		keep = append(keep, idx)
	}
	for i := 0; i < 3000; i++ {
		idx, ok := c.Get(Key{Layer: 3, Off: uint64(i), N: 1}, fill(byte(i)))
		if !ok {
			t.Fatalf("Get %d failed: no eviction", i)
		}
		if c.Page(idx)[0] != byte(i) {
			t.Fatal("wrong content")
		}
		c.Unref(idx)
	}
	for _, idx := range keep {
		if c.Page(idx)[0] != 7 {
			t.Fatal("a pinned page was evicted")
		}
	}
	// Pretend slot 63 belonged to a process that died with pins.
	s := uint64(hSlots + 63*slotSize)
	*c.p32(s) = 0x7ffffff0
	*c.p64(c.ent(keep[0]) + ePins) |= 1 << 63
	c.lock()
	c.reapSlots()
	c.unlock()
	if c.u64(c.ent(keep[0])+ePins)&(1<<63) != 0 || c.u32(s) != 0 {
		t.Fatal("dead slot not reaped")
	}
	_ = strconv.Itoa
}
