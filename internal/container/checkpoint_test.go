package container

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/bacon/internal/whptest"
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

// counter reads /tmp/n of a container. The container runs and writes the file
// anew each time, emptying it first: a file that is empty, or not there yet,
// is looked at again. On a busy machine either can last for seconds.
func counter(t *testing.T, c *Container) int {
	t.Helper()
	w := vfs.Walker{Root: c.Root}
	b := make([]byte, 32)
	var k int
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		n, err := w.Lookup(c.Root, "/tmp/n", true)
		if err == nil {
			k, _ = n.Contents().ReadAt(b, 0)
		}
		if k > 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("/tmp/n: nothing in it: %v", err)
		}
	}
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
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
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
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	fi, _ := os.Stat(CheckpointPath(store, nid))
	before := counter(t, c)
	c.Close()
	t.Logf("checkpoint at n=%d (%d KiB), source output %d bytes", before, fi.Size()>>10, len(out1.String()))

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
	// The copy should go on at once, but runners can be slow to start it
	// (macOS on GitHub took more than a second): wait until it has written a
	// line and gone past the checkpoint, up to a deadline.
	start := time.Now()
	var after int
	var o string
	for end := start.Add(40 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		after, o = counter(t, r), out2.String()
		if after > before && strings.Contains(o, "\n") || time.Now().After(end) {
			break
		}
	}
	if after <= before-1 {
		t.Fatalf("copy did not continue: n=%d after restore, %d at checkpoint", after, before)
	}
	if !strings.Contains(o, "n=") {
		t.Fatalf("no output from the copy after %v (n=%d, %d at checkpoint): %q", time.Since(start).Round(time.Millisecond), after, before, o)
	}
	first := strings.SplitN(o, "\n", 2)[0]
	t.Logf("copy continued: first line %q, n=%d after %v", first, after, time.Since(start).Round(time.Millisecond))
	if n, _ := strconv.Atoi(strings.TrimPrefix(first, "n=")); n < before-2 || n > before+3 {
		t.Fatalf("copy started at %s, checkpoint was at n=%d", first, before)
	}
}

// TestCheckpointZombie checkpoints a container with a process that ended and
// that its parent has not asked about. Its address space is released; restoring
// it once looked at page tables that were no longer there.
func TestCheckpointZombie(t *testing.T) {
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("alpine")
	if err != nil {
		whptest.Skip(t, "needs the alpine image:", err)
	}
	// sleep takes the place of the shell and never waits for its child.
	const zombies = `n=0; for f in /proc/[0-9]*/stat; do case "$(cat $f 2>/dev/null)" in *") Z "*) n=$((n+1));; esac; done; echo $n`
	var out syncBuf
	spec := Spec{Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out,
		Cmd: []string{"sh", "-c", "(exit 0) & exec sleep 60"}}
	c, err := Create(store, testID(), spec)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Remove()
	if err := c.Start(); err != nil {
		c.Close()
		t.Fatal(err)
	}
	waitFor(t, c, "1", "sh", "-c", zombies)
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	c.Close()
	if err != nil {
		t.Fatal(err)
	}
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	if got := run(t, r, "sh", "-c", zombies); got != "1" {
		t.Errorf("%s ended processes wait in the copy, want 1", got)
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
	whptest.Need(t)
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("redis:alpine")
	if err != nil {
		whptest.Skip(t, "needs the redis:alpine image:", err)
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
		t.Fatal(err)
	}
	defer c.Close()
	// Loading the modules of the image can take more than a second.
	for end := time.Now().Add(20 * time.Second); run(t, c, "redis-cli", "ping") != "PONG"; {
		if time.Now().After(end) {
			t.Fatalf("redis did not start (log %q)", out.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got := run(t, c, "redis-cli", "set", "seed", "hello"); got != "OK" {
		t.Fatalf("set: %q (log %q)", got, out.String())
	}
	nid := testID()
	start := time.Now()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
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
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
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

// waitFor runs argv in c until its output contains want.
func waitFor(t *testing.T, c *Container, want string, argv ...string) {
	t.Helper()
	var out string
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if out = run(t, c, argv...); strings.Contains(out, want) {
			return
		}
	}
	t.Fatalf("%v: no %q in %q", argv, want, out)
}

// terminalsAndWatches runs a process on a pseudo-terminal and one as another
// user, writes lines from /tmp/in to the terminal, and logs inotify events.
const terminalsAndWatches = `
import ctypes, os, pty, select, struct
libc = ctypes.CDLL(None)
nobody = os.fork()
if nobody == 0:
    os.setresgid(65534, 65534, 65534); os.setresuid(65534, 65534, 65534)
    os.execlp("sleep", "sleep", "1000")
open("/tmp/nobody", "w").write(str(nobody))
pid, master = pty.fork()
if pid == 0:
    os.execlp("sh", "sh", "-c", "while read l; do echo pty:$l:$(tty) >>/tmp/pty; done")
os.mkfifo("/tmp/in")
fifo = os.open("/tmp/in", os.O_RDWR)
ino = libc.inotify_init1(0)
names = {}
for d in ("/data", "/single"):
    names[libc.inotify_add_watch(ino, d.encode(), 0x100 | 0x2)] = d
open("/tmp/ready", "w").close()
while True:
    for fd in select.select([fifo, master, ino], [], [])[0]:
        b = os.read(fd, 4096)
        if fd == fifo:
            os.write(master, b)
        elif fd == ino:
            with open("/tmp/events", "a") as f:
                while b:
                    wd, mask, cookie, n = struct.unpack("iIII", b[:16])
                    print(names[wd], b[16:16+n].rstrip(b"\0").decode(), file=f)
                    b = b[16+n:]
`

// TestCheckpointTerminalsAndWatches checks that pseudo-terminals, inotify
// watches (also of changes on the host) and credentials work in the copy.
func TestCheckpointTerminalsAndWatches(t *testing.T) {
	whptest.Need(t)
	if !vfs.HostWatchSupported {
		t.Skip("bind mounts do not follow host changes on this OS yet")
	}
	store, err := image.Open(image.DefaultRoot())
	if err != nil {
		whptest.Skip(t, err)
	}
	im, err := store.Lookup("python:3-alpine")
	if err != nil {
		whptest.Skip(t, "needs the python:3-alpine image:", err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "old"), []byte("1"), 0o644)
	single := filepath.Join(t.TempDir(), "single")
	os.WriteFile(single, []byte("1"), 0o644)
	caps := kernel.DefaultCaps &^ 1 // no chown
	var out syncBuf
	spec := Spec{
		Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out, Caps: &caps,
		Binds: []Bind{{Host: dir, Guest: "/data"}, {Host: single, Guest: "/single"}},
		Cmd:   []string{"python3", "-u", "-c", terminalsAndWatches},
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
	status := []string{"sh", "-c", "grep -hE '^(Uid|Gid|Cap|NoNew)' /proc/1/status /proc/$(cat /tmp/nobody)/status"}
	send := func(c *Container, s string) { run(t, c, "sh", "-c", "echo "+s+" >/tmp/in") }
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, c, "ready", "ls", "/tmp")
	waitFor(t, c, "65534", status...)
	send(c, "before")
	waitFor(t, c, "pty:before", "cat", "/tmp/pty")
	write(filepath.Join(dir, "first"), "x")
	waitFor(t, c, "first", "cat", "/tmp/events")
	creds := run(t, c, status...)
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	c.Close()
	write(filepath.Join(dir, "meanwhile"), "x") // while nobody is watching

	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	if got := run(t, r, status...); got != creds {
		t.Errorf("credentials changed from\n%s\nto\n%s", creds, got)
	}
	send(r, "after")
	waitFor(t, r, "pty:after", "cat", "/tmp/pty")
	waitFor(t, r, "meanwhile", "cat", "/tmp/events")
	run(t, r, "sh", "-c", ": >/tmp/events")
	write(filepath.Join(dir, "late"), "x")
	waitFor(t, r, "late", "cat", "/tmp/events")
	write(single, "changed")
	waitFor(t, r, "single", "cat", "/tmp/events")
	waitFor(t, r, "changed", "cat", "/single")
	// A new terminal gets the next number, not the one in use.
	if got := run(t, r, "python3", "-c", "import os; print(os.ttyname(os.openpty()[1]))"); !strings.Contains(got, "/dev/pts/1") {
		t.Errorf("new terminal is %q, want /dev/pts/1", got)
	}
}

// ckFile is the checkpoint file Checkpoint kept open, as the shim hands it on.
func ckFile(store *image.Store, id string, h uintptr) *os.File {
	if h == 0 {
		return nil
	}
	return os.NewFile(h, CheckpointPath(store, id))
}

// checkpointCopy checkpoints c for a copy, nid, and moves the copy into
// place as the server does (TakeFork: on Linux it is written within c's
// own directories).
func checkpointCopy(c *Container, store *image.Store, nid string) (uintptr, error) {
	ck, err := c.Checkpoint(store, nid)
	if err == nil {
		err = TakeFork(store, c.ID, nid)
	}
	return ck, err
}

// TestCheckpointLocks checks that the copy of a container keeps the file
// locks of its processes.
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
	var out syncBuf
	spec := Spec{
		Image: im, RAM: 256 << 20, MemFS: true, Stdout: &out, Stderr: &out,
		Cmd: []string{"sh", "-c", `flock /tmp/l -c 'touch /tmp/held; sleep 600'`},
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
	for i := 0; run(t, c, "sh", "-c", "test -e /tmp/held && echo yes") != "yes"; i++ {
		if i == 100 {
			c.Close()
			t.Fatalf("the lock was not taken; output %q", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	const probe = `flock -n /tmp/l true && echo free || echo held`
	if got := run(t, c, "sh", "-c", probe); got != "held" {
		c.Close()
		t.Fatalf("source: the lock is %s", got)
	}
	nid := testID()
	ck, err := checkpointCopy(c, store, nid)
	c.Close()
	if err != nil {
		t.Fatal(err)
	}
	r, err := Restore(store, nid, spec, ckFile(store, nid, ck))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Remove()
	defer r.Close()
	if got := run(t, r, "sh", "-c", probe); got != "held" {
		t.Fatalf("copy: the lock is %s", got)
	}
	if got := run(t, r, "sh", "-c", `grep -c FLOCK /proc/locks`); got != "1" {
		t.Errorf("copy: %s flock locks in /proc/locks, want 1", got)
	}
}
