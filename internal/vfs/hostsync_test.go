package vfs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

type recorder struct {
	mu  sync.Mutex
	log []string
}

func (r *recorder) notify(dir *Inode, name string, n *Inode, ev HostEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, []string{"created ", "removed ", "modified "}[ev]+name)
}

// take waits for the notifications to end and returns them.
func (r *recorder) take() string {
	last := -1
	for {
		time.Sleep(200 * time.Millisecond)
		r.mu.Lock()
		if len(r.log) == last || len(r.log) == 0 && last == 0 {
			s := strings.Join(r.log, ",")
			r.log = nil
			r.mu.Unlock()
			return s
		}
		last = len(r.log)
		r.mu.Unlock()
	}
}

// wait waits until the notifications so far are ok, or for 30 seconds, then
// for them to end, and returns them. On a busy machine they may start late,
// or pause for longer than take waits; what is lost does not come at all.
func (r *recorder) wait(ok func(log string) bool) string {
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		r.mu.Lock()
		log := strings.Join(r.log, ",")
		r.mu.Unlock()
		if ok(log) {
			break
		}
	}
	return r.take()
}

// changes returns notifications without the ones that only show steps of a
// single change by a Windows program. os.WriteFile truncates and then writes,
// and Windows may report that in two batches, so that both states are seen:
// "modified a,modified a", or "created b,modified b" for a new file.
func changes(log string) string {
	var out []string
	for _, e := range strings.Split(log, ",") {
		if n := len(out); n > 0 && e == out[n-1] ||
			n > 0 && strings.HasPrefix(e, "modified ") && out[n-1] == "created "+strings.TrimPrefix(e, "modified ") {
			continue
		}
		out = append(out, e)
	}
	return strings.Join(out, ",")
}

func watched(t *testing.T, only string) (string, *Inode, *recorder) {
	if !HostWatchSupported {
		t.Skip("bind mounts do not follow host changes on this OS yet")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a"), []byte("old"), 0o644)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	// Windows advances file times only every 15.6 ms, so a write right after
	// these could leave the time as it was.
	past := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(dir, "a"), past, past)
	os.Chtimes(filepath.Join(dir, "sub"), past, past)
	root, err := NewHostDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	root.Names()
	r := &recorder{}
	stop, err := WatchHost(root, only, r.notify)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return dir, root, r
}

func contents(n *Inode) string {
	b := make([]byte, 100)
	k, _ := n.Data.ReadAt(b, 0)
	return string(b[:k])
}

func TestWatchHostChanges(t *testing.T) {
	dir, root, r := watched(t, "")
	a := root.Child("a")
	expect := func(what string, want ...string) {
		t.Helper()
		wanted := func(log string) bool { return slices.Contains(want, changes(log)) }
		got := changes(r.wait(wanted))
		if slices.Contains(want, got) {
			return
		}
		t.Errorf("%s: got %q, want %q", what, got, want[0])
	}
	mtime := a.Mtime
	os.WriteFile(filepath.Join(dir, "a"), []byte("new text"), 0o644)
	expect("write", "modified a")
	if root.Child("a") != a || contents(a) != "new text" || !a.Mtime.After(mtime) {
		t.Errorf("after write: %q, %v", contents(a), a.Mtime)
	}
	os.WriteFile(filepath.Join(dir, "b"), []byte("b"), 0o644)
	expect("create", "created b")
	if root.Child("b") == nil {
		t.Fatal("new file is not visible")
	}
	// What editors do to replace a file at once. Windows refuses it while the
	// file is open, which it still is after the read above.
	time.Sleep(2*idleClose + 500*time.Millisecond)
	os.WriteFile(filepath.Join(dir, "a~"), []byte("replaced"), 0o644)
	if err := os.Rename(filepath.Join(dir, "a~"), filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	replaced := func(log string) bool { return strings.Contains(log, "modified a") }
	if got := r.wait(replaced); !replaced(got) {
		t.Errorf("replace: %q", got)
	}
	if contents(root.Child("a")) != "replaced" || root.Child("a~") != nil {
		t.Errorf("after replace: %q, %v", contents(root.Child("a")), root.Names())
	}
	os.Rename(filepath.Join(dir, "b"), filepath.Join(dir, "B"))
	expect("change case", "removed b,created B")
	os.Remove(filepath.Join(dir, "B"))
	expect("remove", "removed B")
	// A directory that is not in memory yet needs no notification.
	os.WriteFile(filepath.Join(dir, "sub", "x"), nil, 0o644)
	expect("unknown directory", "")
	if root.Child("sub").Child("x") == nil {
		t.Error("sub/x is not visible")
	}
	os.RemoveAll(filepath.Join(dir, "sub"))
	// The notification for sub from the creation of x may come only after
	// RemoveAll. Then sub goes from the tree first, and x with it unreported.
	expect("remove tree", "removed x,removed sub", "removed sub")
}

// TestWatchHostOwn checks that changes by guests are not reported.
func TestWatchHostOwn(t *testing.T) {
	dir, root, r := watched(t, "")
	n, err := root.Create("g", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	release, _ := n.Open(true)
	w, _ := n.Writable()
	w.WriteAt([]byte("guest"), 0)
	time.Sleep(50 * time.Millisecond)
	w.WriteAt([]byte("guest again"), 0)
	time.Sleep(300 * time.Millisecond)
	release()
	if got := r.take(); got != "" {
		t.Errorf("create and write: %q", got)
	}
	if err := Rename(root, "g", root, "G"); err != nil {
		t.Fatal(err)
	}
	sub := root.Child("sub")
	if err := Rename(root, "G", sub, "h"); err != nil {
		t.Fatal(err)
	}
	if got := r.take(); got != "" {
		t.Errorf("rename: %q", got)
	}
	if sub.Child("h") != n || root.Child("g") != nil || root.Child("G") != nil {
		t.Errorf("after rename: %v", root.Names())
	}
	sub.Unlink("h")
	root.Rmdir("sub")
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 300 {
				name := fmt.Sprint("f", i)
				c, err := root.Create(name, S_IFREG|0o644, 0, 0)
				if err != nil {
					t.Error(err)
					return
				}
				w, _ := c.Writable()
				w.WriteAt([]byte("x"), 0)
				if j%2 == 0 {
					Rename(root, name, root, "a"+name)
					name = "a" + name
				}
				if err := root.Unlink(name); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if got := r.take(); got != "" {
		t.Errorf("many changes: %q", got)
	}
	// The host is noticed right after the guest.
	a := root.Child("a")
	w, _ = a.Writable()
	w.WriteAt([]byte("guest"), 0)
	time.Sleep(5 * time.Millisecond)
	os.WriteFile(filepath.Join(dir, "a"), []byte("host"), 0o644)
	modified := func(log string) bool { return changes(log) == "modified a" }
	if got := r.wait(modified); !modified(got) {
		t.Errorf("host after guest: %q", got)
	}
}

func TestWatchHostReplaceOpen(t *testing.T) {
	dir, root, r := watched(t, "")
	a := root.Child("a")
	release, _ := a.Open(false)
	defer release()
	os.WriteFile(filepath.Join(dir, "tmp"), []byte("new"), 0o644)
	if err := os.Rename(filepath.Join(dir, "tmp"), filepath.Join(dir, "a")); err != nil {
		t.Skip(err)
	}
	r.wait(func(string) bool { return contents(root.Child("a")) == "new" })
	if contents(a) != "old" || contents(root.Child("a")) != "new" {
		t.Errorf("open file %q, path %q", contents(a), contents(root.Child("a")))
	}
}

func TestWatchHostOverflow(t *testing.T) {
	dir, root, r := watched(t, "")
	long := strings.Repeat("n", 200)
	for i := range 3000 {
		os.WriteFile(filepath.Join(dir, fmt.Sprint(long, i)), nil, 0o644)
	}
	created := func(log string) int { return strings.Count(log, "created") }
	if got := created(r.wait(func(log string) bool { return created(log) >= 3000 })); got != 3000 {
		t.Errorf("%d files reported", got)
	}
	if n := len(root.Names()); n != 3002 {
		t.Errorf("%d entries", n)
	}
}

func TestWatchHostFile(t *testing.T) {
	dir, root, r := watched(t, "a")
	a := root.Child("a")
	os.WriteFile(filepath.Join(dir, "other"), nil, 0o644)
	os.Remove(filepath.Join(dir, "a"))
	if got := r.take(); got != "" {
		t.Errorf("other changes: %q", got)
	}
	os.WriteFile(filepath.Join(dir, "a"), []byte("back"), 0o644)
	// The file may be seen empty first, which is a change of its own.
	if got := r.wait(func(log string) bool { return log != "" && contents(a) == "back" }); !strings.HasPrefix(got, "modified a") || contents(a) != "back" {
		t.Errorf("%q, %q", got, contents(a))
	}
}

// TestWatchHostMeta changes modes and links in another container with the
// same mount.
func TestWatchHostMeta(t *testing.T) {
	dir, root, r := watched(t, "")
	other := hostDir(t, dir)
	a := other.Child("a")
	if err := a.ChangeMeta(func() { a.Mode, a.UID = S_IFREG|0o640, 12 }); err != nil {
		t.Skip(err)
	}
	other.Symlink("link", "a", 0, 0)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if n := root.Child("a"); n.Mode == S_IFREG|0o640 && n.UID == 12 && root.Child("link") != nil {
			break
		} else if time.Now().After(end) {
			t.Fatalf("mode %o, owner %d, link %v", n.Mode, n.UID, root.Child("link"))
		}
	}
	r.take()
	other.Unlink("link")
	other.Symlink("link", "elsewhere", 0, 0)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if n := root.Child("link"); n != nil && n.Target == "elsewhere" {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the link: %v", n)
		}
	}
}
