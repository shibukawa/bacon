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

// TestCheckpointGoProgram checkpoints a static Go program, which is fixed
// at a low address (the stub backend translates its code), and restores
// it.
func TestCheckpointGoProgram(t *testing.T) {
	whptest.Need(t)
	if runtime.GOARCH != "arm64" {
		t.Skip("an arm64 program")
	}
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
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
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
	time.Sleep(time.Second)
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	before := counter(t, c)
	c.Close()
	if before < 2 {
		t.Fatalf("the program counted to %d in a second: %q", before, out1.String())
	}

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
	time.Sleep(time.Second)
	after := counter(t, r)
	o := out2.String()
	first := strings.SplitN(o, "\n", 2)[0]
	n, _ := strconv.Atoi(strings.TrimPrefix(first, "n="))
	t.Logf("checkpoint at n=%d; the copy began with %q and is at %d after 1s", before, first, after)
	if after <= before || n < before-2 || n > before+3 {
		t.Fatalf("the copy did not go on: %q, n=%d", o, after)
	}
}

// TestCheckpointLocks checkpoints testdata/flock holding a flock lock, a
// POSIX record lock and an OFD lock, which children check before each step
// of its count. The copy keeps counting: its locks are still there.
func TestCheckpointLocks(t *testing.T) {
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
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "flock"), ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", "flock")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cannot build test binary: %v\n%s", err, out)
	}
	var out1, out2 syncBuf
	spec := Spec{
		Image: im, RAM: 256 << 20, Stdout: &out1, Stderr: &out1,
		Binds: []Bind{{Host: dir, Guest: "/prog", ReadOnly: true}},
		Cmd:   []string{"/prog/flock", "hold"},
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
	time.Sleep(time.Second)
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	before := counter(t, c)
	c.Close()
	if before < 2 {
		t.Fatalf("the program counted to %d in a second: %q", before, out1.String())
	}
	spec.Stdout, spec.Stderr = &out2, &out2
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	time.Sleep(time.Second)
	after := counter(t, r)
	if o := out2.String(); after <= before+2 || strings.Contains(o, "lost") {
		t.Fatalf("the copy lost its locks: %q, n=%d at checkpoint, %d after", o, before, after)
	}
}
