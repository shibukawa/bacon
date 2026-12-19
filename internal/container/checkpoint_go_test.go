package container

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestCheckpointGoProgram checkpoints a static Go program, with its threads,
// signals and thread-local storage, and restores it. On arm64 the program
// is fixed at a low address, so the stub backend translates its code, and
// translates it again on restore.
func TestCheckpointGoProgram(t *testing.T) {
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
	}
	dir := t.TempDir()
	src := `package main

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

func main() {
	for i := 1; ; i++ {
		os.WriteFile("/tmp/n", []byte(strconv.Itoa(i)), 0o644)
		fmt.Printf("n=%d\n", i)
		time.Sleep(50 * time.Millisecond)
	}
}
`
	os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644)
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module c\ngo 1.24\n"), 0o644)
	cmd := exec.Command("go", "build", "-o", "count", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build a Go program: %v: %s", err, out)
	}

	var out1, out2 syncBuf
	spec := Spec{
		Image: im, RAM: 256 << 20, Stdout: &out1, Stderr: &out1,
		Binds: []Bind{{Host: dir, Guest: "/prog", ReadOnly: true}},
		Cmd:   []string{"/prog/count"},
	}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	if err := c.Start(); err != nil {
		c.Close()
		t.Fatal(err)
	}
	// A busy machine can take seconds to start the program: wait until it counts.
	for end := time.Now().Add(40 * time.Second); !strings.Contains(out1.String(), "n=5\n"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			c.Close()
			t.Fatalf("the program does not count: %q", out1.String())
		}
	}
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	before := counter(t, c)
	c.Close()

	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	if _, err := os.Stat(CheckpointPath(store, nid)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkpoint file left after restore: %v", err)
	}
	start := time.Now()
	var after int
	var o string
	for end := start.Add(40 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		after, o = counter(t, r), out2.String()
		if after > before && strings.Contains(o, "\n") || time.Now().After(end) {
			break
		}
	}
	first := strings.SplitN(o, "\n", 2)[0]
	n, _ := strconv.Atoi(strings.TrimPrefix(first, "n="))
	t.Logf("checkpoint at n=%d; the copy began with %q and is at %d after %v", before, first, after, time.Since(start).Round(time.Millisecond))
	if after <= before || n < before-2 || n > before+3 {
		t.Fatalf("the copy did not go on: %q, n=%d", o, after)
	}
}
