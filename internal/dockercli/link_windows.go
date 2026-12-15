package dockercli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// On Windows, terminals find bacon-docker.exe because its directory is on
// Path: Publish puts it at the front of the Path of the user, which is in
// the registry and needs no administrator. Only this one entry is ever added
// or removed; the rest of the value stays as it is, variables like
// %USERPROFILE% included.
//
// The name docker is a hard link beside bacon-docker.exe: symbolic links
// need a right that users do not have, and the plugins are found beside the
// program. It is found as soon as the directory is on Path.

const (
	userEnvironment    = `Environment`
	machineEnvironment = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`
)

func (l *Link) key() string {
	if l.Key != "" {
		return l.Key
	}
	return userEnvironment
}

func (l *Link) path() string { return filepath.Join(filepath.Dir(l.Command), "docker.exe") }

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
func (l *Link) setUserPath(dir string, add bool) error {
	old, typ, err := readPath(registry.CURRENT_USER, l.key())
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
	k, _, err := registry.CreateKey(registry.CURRENT_USER, l.key(), registry.SET_VALUE)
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
	if l.Key == "" {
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
func (l *Link) onPath(dir string) (dirs []string, found bool) {
	var entries []string
	if l.Key == "" {
		machine, _, _ := readPath(registry.LOCAL_MACHINE, machineEnvironment)
		entries = strings.Split(machine, ";")
	}
	user, _, _ := readPath(registry.CURRENT_USER, l.key())
	entries = append(entries, strings.Split(user, ";")...)
	for _, e := range entries {
		if sameDir(e, dir) {
			found = true
		}
		dirs = append(dirs, strings.Trim(expand(e), "\" "))
	}
	return dirs, found
}

// Publish makes terminals find bacon-docker: its directory goes on the
// user's Path, unless it is on a Path already.
func (l *Link) Publish() error {
	dir := filepath.Dir(l.Command)
	if _, found := l.onPath(dir); found {
		return nil
	}
	return l.setUserPath(dir, true)
}

// Unpublish takes the directory from the user's Path.
func (l *Link) Unpublish() error { return l.setUserPath(filepath.Dir(l.Command), false) }

func (l *Link) Status() LinkStatus {
	st := LinkStatus{Path: l.path()}
	st.Made = sameFile(st.Path, l.Command)
	dirs, found := l.onPath(filepath.Dir(l.Command))
	st.OnPath = found
	// What a terminal takes for "docker", in the order of PATHEXT.
	if first := firstIn(dirs, []string{"docker.com", "docker.exe", "docker.bat", "docker.cmd"}); first != "" && !sameFile(first, l.Command) {
		st.First = first
	}
	return st
}

// Make puts the name docker beside bacon-docker.
func (l *Link) Make() error {
	p := l.path()
	if sameFile(p, l.Command) {
		return nil
	}
	os.Remove(p) // one of an earlier package
	err := os.Link(l.Command, p)
	if errors.Is(err, os.ErrPermission) {
		// An installation for all users, in Program Files.
		return fmt.Errorf("%w: only an administrator can add the name docker to %s, which is for all users", err, filepath.Dir(p))
	}
	return err
}

// Remove deletes the name docker.
func (l *Link) Remove() error {
	if err := os.Remove(l.path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
