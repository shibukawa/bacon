package vfs

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// throughBroker makes this process open what is in dirs as a confined one
// does, through s.
func throughBroker(t *testing.T, s *HostServer, dirs ...string) {
	SetHostBroker(func(r HostRequest) (HostReply, error) { return s.Do(r), nil })
	SetHostRoots(dirs)
	t.Cleanup(func() { hostBroker = nil })
}

// TestThroughBroker runs the tests of bind mounts again, through a
// HostServer.
func TestThroughBroker(t *testing.T) {
	tmp := Resolve(os.TempDir())
	for _, x := range []struct {
		name string
		f    func(*testing.T)
	}{
		{"HostFileOpenHandle", TestHostFileOpenHandle},
		{"RenameCaseOnly", TestRenameCaseOnly},
		{"RenameDirOpenHandle", TestRenameDirOpenHandle},
		{"HostFileReleased", TestHostFileReleased},
		{"HostFileBusy", TestHostFileBusy},
		{"HostSync", TestHostSync},
		{"HostHardLink", TestHostHardLink},
		{"HostMeta", TestHostMeta},
		{"HostTmpfile", TestHostTmpfile},
		{"HostNames", TestHostNames},
		{"HostLinkEscape", TestHostLinkEscape},
		{"WatchHostChanges", TestWatchHostChanges},
		{"WatchHostOwn", TestWatchHostOwn},
		{"WatchHostReplaceOpen", TestWatchHostReplaceOpen},
		{"WatchHostOverflow", TestWatchHostOverflow},
		{"WatchHostFile", TestWatchHostFile},
		{"WatchHostMeta", TestWatchHostMeta},
		{"ReadOnlyHostDir", TestReadOnlyHostDir},
	} {
		t.Run(x.name, func(t *testing.T) {
			throughBroker(t, NewHostServer().With(tmp, false), tmp, os.TempDir())
			x.f(t)
		})
	}
}

// TestHostServer asks for what a process that a guest took over might.
func TestHostServer(t *testing.T) {
	dir := Resolve(t.TempDir())
	for _, d := range []string{"rw", "ro", "rw/sub", "out", "rw-not"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"rw/f", "ro/f", "out/secret", "out/file", "rw-not/f"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, "rw", "junction"), filepath.Join(dir, "out")).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v: %s", err, out)
	}
	s := NewHostServer().With(filepath.Join(dir, "rw"), false).With(filepath.Join(dir, "ro"), true).With(filepath.Join(dir, "out", "file"), true)

	const file, meta = windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_NON_DIRECTORY_FILE, windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_OPEN_REPARSE_POINT
	for _, x := range []struct {
		path                         string
		access, disposition, options uint32
		ok                           bool
	}{
		{`rw\f`, windows.GENERIC_READ | windows.GENERIC_WRITE, windows.FILE_OPEN, file, true},
		{`RW\F`, windows.GENERIC_READ, windows.FILE_OPEN, file, true},
		{`rw\new`, windows.GENERIC_WRITE | windows.DELETE, windows.FILE_CREATE, file, true},
		{`rw`, windows.FILE_LIST_DIRECTORY, windows.FILE_OPEN, meta, true},
		{`ro\f`, windows.GENERIC_READ, windows.FILE_OPEN, file, true},
		{`out\file`, windows.GENERIC_READ, windows.FILE_OPEN, file, true},
		{`out`, windows.FILE_LIST_DIRECTORY, windows.FILE_OPEN, meta, true}, // to follow changes of the file

		{`ro\f`, windows.GENERIC_WRITE, windows.FILE_OPEN, file, false},
		{`ro\f`, windows.DELETE, windows.FILE_OPEN, file, false},
		{`ro\f`, windows.FILE_WRITE_EA, windows.FILE_OPEN, meta, false},
		{`ro\f`, windows.GENERIC_READ, windows.FILE_OVERWRITE_IF, file, false},
		{`ro\new`, windows.GENERIC_READ, windows.FILE_CREATE, file, false},
		{`rw\f`, windows.WRITE_DAC, windows.FILE_OPEN, meta, false},
		{`rw\f`, windows.WRITE_OWNER, windows.FILE_OPEN, meta, false},
		{`rw\f`, windows.GENERIC_ALL, windows.FILE_OPEN, meta, false},
		{`rw\f`, windows.MAXIMUM_ALLOWED, windows.FILE_OPEN, meta, false},
		{`rw\f`, windows.GENERIC_READ, windows.FILE_OPEN, file | windows.FILE_OPEN_FOR_BACKUP_INTENT, false},
		{`rw\f`, windows.GENERIC_READ, windows.FILE_OPEN, file | windows.FILE_DELETE_ON_CLOSE, false},
		{`rw\f:stream`, windows.GENERIC_WRITE, windows.FILE_CREATE, file, false},
		{`out\secret`, windows.GENERIC_READ, windows.FILE_OPEN, file, false},
		{`out\file`, windows.GENERIC_WRITE, windows.FILE_OPEN, file, false},
		{`rw\..\out\secret`, windows.GENERIC_READ, windows.FILE_OPEN, file, false},
		{`rw\junction\secret`, windows.GENERIC_READ, windows.FILE_OPEN, file, false},
		{`rw\junction`, windows.FILE_LIST_DIRECTORY, windows.FILE_OPEN, windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_DIRECTORY_FILE, false},
		{`rw-not\f`, windows.GENERIC_READ, windows.FILE_OPEN, file, false},
		{``, windows.FILE_LIST_DIRECTORY, windows.FILE_OPEN, meta, false},
	} {
		a := s.Do(HostRequest{Op: "open", Path: dir + `\` + x.path, Access: x.access, Disposition: x.disposition, Options: x.options})
		if a.Handle != 0 {
			windows.CloseHandle(windows.Handle(a.Handle))
		}
		if (a.Handle != 0) != x.ok {
			t.Errorf("open %q for %#x, disposition %d, options %#x: error %d, want ok = %v", x.path, x.access, x.disposition, x.options, a.Err, x.ok)
		}
	}
	for _, p := range []string{`rw\f`, `\\?\` + dir + `\rw\f`, `\??\C:\Windows\win.ini`, `C:`, ``} {
		if a := s.Do(HostRequest{Op: "open", Path: p, Access: windows.GENERIC_READ, Disposition: windows.FILE_OPEN, Options: file}); a.Handle != 0 {
			t.Errorf("open %q: allowed", p)
		}
	}
	for _, x := range []struct {
		op, from, to string
		ok           bool
	}{
		{"link", `rw\f`, `rw\sub\g`, true},
		{"rename", `rw\sub\g`, `rw\h`, true},
		{"rename", `rw\h`, `out\h`, false},
		{"rename", `rw\h`, `ro\h`, false},
		{"rename", `rw\h`, `rw\junction\h`, false},
		{"rename", `rw\junction\secret`, `rw\stolen`, false},
		{"link", `rw\junction\secret`, `rw\stolen`, false},
		{"link", `out\secret`, `rw\stolen`, false},
		{"link", `ro\f`, `rw\stolen`, false},
		{"rename", `ro\f`, `ro\g`, false},
		{"rename", `rw`, `rw2`, false},
		{"unknown", `rw\h`, `rw\i`, false},
	} {
		if a := s.Do(HostRequest{Op: x.op, Path: dir + `\` + x.from, To: dir + `\` + x.to}); (a.Err == 0) != x.ok {
			t.Errorf("%s %q to %q: error %d, want ok = %v", x.op, x.from, x.to, a.Err, x.ok)
		}
	}
}

// TestHostServerErrors: the errors are the ones that the process would get.
func TestHostServerErrors(t *testing.T) {
	dir := Resolve(t.TempDir())
	throughBroker(t, NewHostServer().With(dir, false), dir)
	r := openHostRoot(dir)
	if err := r.mkdir(filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	f, err := r.open(filepath.Join(dir, "d", "f"), os.O_RDWR|os.O_CREATE|os.O_EXCL)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := r.mkdir(filepath.Join(dir, "d")); !os.IsExist(err) {
		t.Errorf("mkdir of a directory that is there: %v", err)
	}
	if _, err := r.lstat(filepath.Join(dir, "none")); !os.IsNotExist(err) {
		t.Errorf("stat of nothing: %v", err)
	}
	if _, err := r.lstat(filepath.Join(dir, "none", "none")); !os.IsNotExist(err) {
		t.Errorf("stat in nothing: %v", err)
	}
	if err := r.remove(filepath.Join(dir, "d")); !errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
		t.Errorf("removing a directory with a file: %v", err)
	}
	if EmptyHostDir(filepath.Join(dir, "d")) {
		t.Error("the directory is not empty")
	}
	if err := r.remove(filepath.Join(dir, "d", "f")); err != nil {
		t.Error(err)
	}
	if !EmptyHostDir(filepath.Join(dir, "d")) {
		t.Error("the directory is empty")
	}
	if err := r.remove(filepath.Join(dir, "d")); err != nil {
		t.Error(err)
	}
}
