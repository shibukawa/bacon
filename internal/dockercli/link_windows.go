package dockercli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// On Windows the link is a hard link beside bacon-docker.exe: symbolic links
// need a right that users do not have, and the plugins are found beside the
// program. For terminals to find it, the directory goes to the front of the
// user's Path, which is in the registry and needs no administrator. Only
// this one entry is ever added or removed; the rest of the value stays as it
// is, variables like %USERPROFILE% included.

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

func (l *Link) Status() LinkStatus {
	st := LinkStatus{Path: l.path()}
	st.Made = sameFile(st.Path, l.Command)
	dir := filepath.Dir(l.Command)
	user, _, _ := readPath(registry.CURRENT_USER, l.key())
	var dirs []string
	if l.Key == "" { // Windows looks into the directories of the machine first
		machine, _, _ := readPath(registry.LOCAL_MACHINE, machineEnvironment)
		dirs = strings.Split(machine, ";")
	}
	for _, e := range strings.Split(user, ";") {
		dirs = append(dirs, e)
		if sameDir(e, dir) {
			st.OnPath = true
		}
	}
	for i := range dirs {
		dirs[i] = strings.Trim(expand(dirs[i]), `" `)
	}
	// What a terminal takes for "docker", in the order of PATHEXT.
	if first := firstIn(dirs, []string{"docker.com", "docker.exe", "docker.bat", "docker.cmd"}); first != "" && !sameFile(first, l.Command) {
		st.First = first
	}
	return st
}

// Make puts the link beside the command and its directory on the user's Path.
func (l *Link) Make() error {
	p := l.path()
	if !sameFile(p, l.Command) {
		os.Remove(p) // one of an earlier package
		if err := os.Link(l.Command, p); err != nil {
			return err
		}
	}
	return l.setUserPath(filepath.Dir(l.Command), true)
}

// Remove deletes the link and takes the directory from the user's Path.
func (l *Link) Remove() error {
	if err := l.setUserPath(filepath.Dir(l.Command), false); err != nil {
		return err
	}
	if err := os.Remove(l.path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
