package vfs

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	. "github.com/shibukawa/bacon/internal/linux"
)

// WSL's chmod stores only $LXMOD, so a file can have a mode but no owner.
// bacon shows root as its owner, and a chown to root must still store that:
// WSL would show the user of the mount.
func TestHostMetaPartial(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "file")
	if err := os.WriteFile(path, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	// All three, then the owner away (an empty value removes one).
	if err := (&hostRoot{}).setMeta(path, nil, hostMeta{mode: S_IFREG | 0o600}); err != nil {
		t.Skip("the file system cannot store it:", err)
	}
	removeEA(t, path, eaUID)
	removeEA(t, path, eaGID)
	if m := readMeta(path); !m.hasMode || m.hasUID || m.hasGID {
		t.Fatalf("set up wrong: %+v", m)
	}

	f := hostDir(t, base).Child("file")
	if err := f.ChangeMeta(func() { f.UID, f.GID = 0, 0 }); err != nil {
		t.Fatal(err)
	}
	if m := readMeta(path); !m.hasUID || !m.hasGID || m.mode != S_IFREG|0o600 {
		t.Fatalf("after chown 0:0 the host has %+v", m)
	}

	// Now that the host has all, the same again stores nothing.
	removeEA(t, path, eaUID)
	if err := f.ChangeMeta(func() { f.UID = 0 }); err != nil {
		t.Fatal(err)
	}
	if readMeta(path).hasUID {
		t.Error("stored although nothing changed")
	}
}

// A mode that could not be stored is tried again, not taken for stored.
func TestHostMetaFailed(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "file")
	if err := os.WriteFile(path, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	f := hostDir(t, base).Child("file")
	f.Host = filepath.Join(base, "missing")
	for range 2 {
		if f.ChangeMeta(func() { f.Mode = S_IFREG | 0o600 }) == nil {
			t.Fatal("no error")
		}
	}
	f.Host = path
	if err := f.ChangeMeta(func() { f.Mode = S_IFREG | 0o600 }); err != nil {
		t.Skip("the file system cannot store it:", err)
	}
	if m := readMeta(path); m.mode != S_IFREG|0o600 {
		t.Errorf("the host has %+v", m)
	}
}

// A directory is flushed once until its entries change.
func TestDirSyncedOnce(t *testing.T) {
	dir := hostDir(t, t.TempDir())
	if dir.Sync(); !dir.dirSynced.Load() {
		t.Fatal("not synced")
	}
	f, err := dir.Create("a", S_IFREG|0o600, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Data.(*HostData).Close()
	if dir.dirSynced.Load() {
		t.Error("still taken for synced after a file was made")
	}
	dir.Sync()
	if err := dir.Unlink("a"); err != nil {
		t.Fatal(err)
	}
	if dir.dirSynced.Load() {
		t.Error("still taken for synced after a file was removed")
	}
}

func removeEA(t *testing.T, path, name string) {
	t.Helper()
	h, err := openMeta(path, windows.FILE_WRITE_EA)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var words [8]uint32
	b := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(words)*4)
	b[5] = byte(len(name))
	copy(b[8:], name)
	var io windows.IO_STATUS_BLOCK
	st, _, _ := procNtSetEa.Call(uintptr(h), uintptr(unsafe.Pointer(&io)), uintptr(unsafe.Pointer(&words[0])), uintptr(8+len(name)+1))
	if uint32(st) != 0 {
		t.Fatal(windows.NTStatus(st))
	}
}
