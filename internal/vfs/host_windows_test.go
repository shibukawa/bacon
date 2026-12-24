package vfs

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Files on a bind mount keep their host handle open; removing and renaming
// them must work anyway.
func TestHostFileOpenHandle(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "existing"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	open := func(n *Inode, write bool) {
		t.Helper()
		release, err := n.Open(write)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
	read := func(n *Inode, want string) {
		t.Helper()
		b := make([]byte, len(want))
		if _, err := n.Data.ReadAt(b, 0); err != nil || string(b) != want {
			t.Fatalf("read %q, %v; want %q", b, err, want)
		}
	}
	gone := func(name string) {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(tmp, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still on the host: %v", name, err)
		}
	}
	create := func(name, content string) *Inode {
		t.Helper()
		n, err := dir.Create(name, S_IFREG|0o644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		open(n, true)
		if _, err := n.Data.(*HostData).WriteAt([]byte(content), 0); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Created by the guest: unlink, keep using it, reuse the name.
	a := create("a", "first")
	if err := dir.Unlink("a"); err != nil {
		t.Fatalf("unlink created file: %v", err)
	}
	gone("a")
	read(a, "first")
	read(create("a", "second"), "second")

	// Present before the mount and opened by a read.
	e := dir.Child("existing")
	open(e, false)
	if err := dir.Unlink("existing"); err != nil {
		t.Fatalf("unlink existing file: %v", err)
	}
	gone("existing")
	read(e, "old")

	// Rename over another open file (the usual "write temp, rename" save).
	c := create("c.tmp", "new")
	if err := Rename(dir, "c.tmp", dir, "a"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	gone("c.tmp")
	read(c, "new")
	if b, err := os.ReadFile(filepath.Join(tmp, "a")); err != nil || string(b) != "new" {
		t.Fatalf("host file after rename: %q, %v", b, err)
	}
}

// A container's writable layer is deleted while its files are still open.
func TestRemoveUpperOpenHandle(t *testing.T) {
	upper := filepath.Join(t.TempDir(), "upper")
	if err := os.Mkdir(upper, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := NewFS(upper).newData()
	if err != nil {
		t.Fatal(err)
	}
	defer d.(*HostData).Close()
	if _, err := d.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(upper); err != nil {
		t.Fatal(err)
	}
}

// Changing only the case of a name refers to the same host file.
func TestRenameCaseOnly(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "readme"), []byte("text"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if err := Rename(dir, "readme", dir, "README"); err != nil {
		t.Errorf("rename: %v", err)
	}
	ents, err := os.ReadDir(tmp)
	if err != nil || len(ents) != 1 || ents[0].Name() != "README" {
		t.Fatalf("host directory after rename: %v, %v", ents, err)
	}
}

// Windows refuses to rename a directory while a file below it is open.
func TestRenameDirOpenHandle(t *testing.T) {
	tmp := t.TempDir()
	root, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	mkdir := func(parent *Inode, name string) *Inode {
		t.Helper()
		d, err := parent.Create(name, S_IFDIR|0o755, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	old := mkdir(root, "old")
	sub := mkdir(old, "sub")
	f, err := sub.Create("f", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	data := f.Data.(*HostData)
	release, err := f.Open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := data.WriteAt([]byte("one"), 0); err != nil {
		t.Fatal(err)
	}

	// Guest threads keep reading while the directory moves.
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		b := make([]byte, 3)
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, err := data.ReadAt(b, 0); err != nil || string(b) != "one" || data.Size() != 3 {
				done <- fmt.Errorf("read %q, %v", b, err)
				return
			}
		}
	}()
	names := []string{"old", "new"}
	for i := range 50 {
		if err := Rename(root, names[i%2], root, names[(i+1)%2]); err != nil {
			t.Fatalf("rename %d: %v", i, err)
		}
	}
	if err := Rename(root, "old", root, "new"); err != nil {
		t.Fatal(err)
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// The open file, new files and removal all use the new location.
	if _, err := data.WriteAt([]byte("two"), 3); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "new", "sub", "f")); err != nil || string(b) != "onetwo" {
		t.Fatalf("host file: %q, %v", b, err)
	}
	g, err := sub.Create("g", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatalf("create below the renamed directory: %v", err)
	}
	g.Data.(*HostData).Close()
	if err := sub.Unlink("f"); err != nil {
		t.Fatalf("unlink below the renamed directory: %v", err)
	}
	b := make([]byte, 6)
	if _, err := data.ReadAt(b, 0); err != nil || string(b) != "onetwo" {
		t.Fatalf("read after unlink: %q, %v", b, err)
	}
}

// openAs opens a file like another Windows program with the given share mode.
func openAs(t *testing.T, path string, share uint32) error {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, share, nil, syscall.OPEN_EXISTING, 0, 0)
	if err == nil {
		syscall.CloseHandle(h)
	}
	return err
}

// Other programs can use a file as soon as the guest has closed it.
func TestHostFileReleased(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "f")
	dir, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	n, err := dir.Create("f", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	const exclusive, shareRead = 0, syscall.FILE_SHARE_READ
	w, err := n.Open(true)
	if err != nil {
		t.Fatal(err)
	}
	if openAs(t, path, shareRead) == nil {
		t.Error("the file is not open while the guest writes")
	}
	w()
	if err := openAs(t, path, exclusive); err != nil {
		t.Errorf("after the guest closed the file: %v", err)
	}

	r1, err := n.Open(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := openAs(t, path, shareRead); err != nil {
		t.Errorf("while the guest only reads: %v", err)
	}
	r2, _ := n.Open(false)
	r1()
	if openAs(t, path, exclusive) == nil {
		t.Error("closed although the guest still has it open")
	}
	r2()
	if err := openAs(t, path, exclusive); err != nil {
		t.Errorf("after the last close: %v", err)
	}

	// Page faults of a mapping have no open file: closed after a while.
	n.SetMapped()
	if _, err := n.Data.(*HostData).WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); openAs(t, path, exclusive) != nil; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("still open 5 s after the last use")
		}
	}

	// A mapping keeps the contents of a removed file.
	if err := dir.Unlink("f"); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	if _, err := n.Data.ReadAt(b, 0); err != nil || b[0] != 'x' {
		t.Errorf("mapped file after unlink: %q, %v", b, err)
	}
	n.Data.(*HostData).Close()
}

func TestHostFileBusy(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "f")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := syscall.UTF16PtrFromString(path)
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Child("f").Open(false); err != EBUSY {
		t.Errorf("got %v, want EBUSY", err)
	}
	syscall.CloseHandle(h)
	release, err := dir.Child("f").Open(false)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestHostSync(t *testing.T) {
	dir, err := NewHostDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n, err := dir.Create("f", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	h := n.Data.(*HostData)
	release, _ := n.Open(true)
	h.WriteAt([]byte("data"), 0)
	release()
	// The data was written through a file that is closed by now.
	if !h.dirty.Load() {
		t.Fatal("not dirty after a write")
	}
	r, _ := n.Open(false)
	if err := n.Sync(); err != nil || h.dirty.Load() {
		t.Errorf("sync: %v, dirty %v", err, h.dirty.Load())
	}
	r()
	h.WriteAt([]byte("more"), 0)
	if err := dir.SyncAll(); err != nil || h.dirty.Load() {
		t.Errorf("sync all: %v, dirty %v", err, h.dirty.Load())
	}
	h.Close()
}

// Removing one name of a hard link must leave the other on the host.
func TestHostHardLink(t *testing.T) {
	tmp := t.TempDir()
	dir, err := NewHostDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	a, err := dir.Create("a", S_IFREG|0o644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	a.Data.(*HostData).WriteAt([]byte("text"), 0)
	a.Data.(*HostData).Close()
	if err := dir.LinkHost("b", a); err != nil {
		t.Fatal(err)
	}
	if err := dir.Unlink("a"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(tmp, "b")); err != nil || string(b) != "text" {
		t.Errorf("remaining name: %q, %v", b, err)
	}
}

// Windows errors with a Linux errno of their own are not EIO in the guest.
func TestHostErrno(t *testing.T) {
	for _, tt := range []struct {
		win  syscall.Errno
		want error
	}{
		{112, ENOSPC},    // ERROR_DISK_FULL
		{4, ENFILE},      // ERROR_TOO_MANY_OPEN_FILES
		{145, ENOTEMPTY}, // ERROR_DIR_NOT_EMPTY
		{223, EFBIG},     // ERROR_FILE_TOO_LARGE
		{1295, EDQUOT},   // ERROR_DISK_QUOTA_EXCEEDED
		{1921, ELOOP},    // ERROR_CANT_RESOLVE_FILENAME
		{1117, nil},      // ERROR_IO_DEVICE: EIO
	} {
		err := &os.PathError{Op: "write", Path: "f", Err: tt.win}
		if got := HostErrno(err); got != tt.want {
			t.Errorf("HostErrno(%d) = %v, want %v", tt.win, got, tt.want)
		}
	}
	if got := hostErr(&os.PathError{Op: "write", Path: "f", Err: syscall.Errno(1117)}); got != EIO {
		t.Errorf("hostErr(ERROR_IO_DEVICE) = %v, want EIO", got)
	}
}
