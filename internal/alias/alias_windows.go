package alias

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// On Windows the name is docker.exe in a directory of its own, which goes on
// the user's Path (in the registry, which needs no administrator). Only this
// one entry is ever added or removed; the rest of the value stays as it is,
// variables like %USERPROFILE% included. Neither a symbolic link (users lack
// the right) nor a hard link (not to a file in Program Files, nor one that
// survives an update of bacon) fits, so docker.exe is a small program that
// runs the bacon named in bacon.target beside it, as docker: see Forward.

// targetFile is the file beside docker.exe with the path of bacon.
const targetFile = "bacon.target"

const (
	userEnvironment    = `Environment`
	machineEnvironment = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`
)

func (n *Name) key() string {
	if n.Key != "" {
		return n.Key
	}
	return userEnvironment
}

// dir is %LOCALAPPDATA%\bacon\alias, as the name is the user's.
func (n *Name) dir() (string, error) {
	if n.Dir != "" {
		return n.Dir, nil
	}
	local, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		return "", err
	}
	return filepath.Join(local, "bacon", "alias"), nil
}

// readPath returns the Path in a registry key, and its type.
func readPath(root registry.Key, key string) (string, uint32, error) {
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", registry.EXPAND_SZ, nil
	}
	if err != nil {
		return "", 0, err
	}
	defer k.Close()
	v, typ, err := k.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", registry.EXPAND_SZ, nil
	}
	return v, typ, err
}

// expand replaces %NAME% in an entry of a Path.
func expand(s string) string {
	if v, err := registry.ExpandString(s); err == nil {
		return v
	}
	return s
}

// sameDir reports whether an entry of a Path names dir.
func sameDir(entry, dir string) bool {
	clean := func(s string) string { return strings.ToLower(filepath.Clean(strings.Trim(expand(s), `" `))) }
	return strings.TrimSpace(entry) != "" && clean(entry) == clean(dir)
}

// without returns a Path without the entries that name dir. All else stays
// to the letter, empty entries too.
func without(value, dir string) string {
	var out []string
	for _, e := range strings.Split(value, ";") {
		if !sameDir(e, dir) {
			out = append(out, e)
		}
	}
	return strings.Join(out, ";")
}

// setUserPath puts dir at the front of the user's Path, or takes it out, and
// tells the running programs. Terminals that are open keep what they have.
func (n *Name) setUserPath(dir string, add bool) error {
	old, typ, err := readPath(registry.CURRENT_USER, n.key())
	if err != nil {
		return err
	}
	value := without(old, dir)
	if add && value == "" {
		value = dir
	} else if add {
		value = dir + ";" + value
	}
	if value == old {
		return nil
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, n.key(), registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if typ == registry.SZ {
		err = k.SetStringValue("Path", value)
	} else {
		err = k.SetExpandStringValue("Path", value)
	}
	if err != nil {
		return err
	}
	if n.Key == "" {
		announce()
	}
	return nil
}

var sendMessageTimeout = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")

// announce tells the programs with windows, Explorer first of all, that the
// environment changed, so that what they start gets the new Path.
func announce() {
	const hwndBroadcast, wmSettingChange, abortIfHung = 0xffff, 0x1a, 0x2
	what, _ := windows.UTF16PtrFromString("Environment")
	var result uintptr
	sendMessageTimeout.Call(hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(what)), abortIfHung, 2000, uintptr(unsafe.Pointer(&result)))
}

// onPath returns the directories that a new terminal looks into, those of
// the machine first as Windows does, and whether dir is among them.
func (n *Name) onPath(dir string) (dirs []string, found bool) {
	var entries []string
	if n.Key == "" {
		machine, _, _ := readPath(registry.LOCAL_MACHINE, machineEnvironment)
		entries = strings.Split(machine, ";")
	}
	user, _, _ := readPath(registry.CURRENT_USER, n.key())
	entries = append(entries, strings.Split(user, ";")...)
	for _, e := range entries {
		if sameDir(e, dir) {
			found = true
		}
		dirs = append(dirs, strings.Trim(expand(e), "\" "))
	}
	return dirs, found
}

// Launcher is the program that becomes docker.exe: bacon-alias.exe, which
// comes with bacon, or else bacon itself (larger, but it forwards the same).
func (n *Name) launcher() string {
	if p := filepath.Join(filepath.Dir(n.Target), "bacon-alias.exe"); isFile(p) {
		return p
	}
	return n.Target
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// Make puts the name docker in front of bacon.
func (n *Name) Make() error {
	dir, err := n.dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	exe := filepath.Join(dir, "docker.exe")
	if err := copyFile(n.launcher(), exe); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, targetFile), []byte(n.Target), 0o644); err != nil {
		return err
	}
	if _, found := n.onPath(dir); found {
		return nil
	}
	return n.setUserPath(dir, true)
}

// copyFile replaces dst with a copy of src. A dst that runs is moved away
// first, which Windows allows.
func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(dst); err == nil && string(old) == string(b) {
		return nil
	}
	os.Remove(dst + ".old")
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(dst, dst+".old"); err != nil {
			return err
		}
	}
	return os.WriteFile(dst, b, 0o755)
}

// Remove deletes the name docker and takes its directory from Path.
func (n *Name) Remove() error {
	dir, err := n.dir()
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range []string{"docker.exe", "docker.exe.old", targetFile} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	os.Remove(dir)
	errs = append(errs, n.setUserPath(dir, false))
	return errors.Join(errs...)
}

func (n *Name) Status() Status {
	dir, err := n.dir()
	if err != nil {
		return Status{}
	}
	st := Status{Path: filepath.Join(dir, "docker.exe")}
	target, _ := os.ReadFile(filepath.Join(dir, targetFile))
	st.Made = isFile(st.Path) && sameFile(string(target), n.Target)
	dirs, found := n.onPath(dir)
	st.OnPath = found
	// What a terminal takes for "docker", in the order of PATHEXT.
	if first := firstIn(dirs, []string{"docker.com", "docker.exe", "docker.bat", "docker.cmd"}); first != "" && !sameFile(first, st.Path) {
		st.First = first
	}
	return st
}

// Forward returns the bacon that docker.exe at self stands for, if self is
// such a docker.exe.
func Forward(self string) (target string, ok bool) {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(self), targetFile))
	if err != nil {
		return "", false
	}
	target = strings.TrimSpace(string(b))
	if target == "" || sameFile(target, self) {
		return "", false
	}
	return target, true
}
