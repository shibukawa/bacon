//go:build unix

package hostos

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// SetEnvCommand sets an environment variable in the usual shell (POSIX shells).
const SetEnvCommand = "export"

// QuoteEnv is name=value as an argument of SetEnvCommand: quoted if the
// shell would split or change it (the store's path on macOS has a space).
func QuoteEnv(name, value string) string {
	if strings.IndexFunc(value, func(c rune) bool { return !strings.ContainsRune(shellSafe, c) }) < 0 {
		return name + "=" + value
	}
	return name + "='" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

const shellSafe = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/:.,_+-=@%"

// Detach makes cmd start in a process group of its own, so that Ctrl+C in a
// terminal reaches only the parent.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Background makes cmd start in a session of its own, so that it outlives
// the terminal it was started from.
func Background(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// TryLock takes an exclusive lock on f without waiting. It reports false if
// another process holds one. The lock goes with f.
func TryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return false, err
}

// OpenExclusive creates the file path if needed and opens it for this
// process alone, until it is closed or the process ends. It returns
// ErrLocked if another process has it open (locked).
func OpenExclusive(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	ok, err := TryLock(f)
	if !ok {
		f.Close()
		if err == nil {
			err = ErrLocked
		}
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return f, nil
}

// WritePrivate replaces a file with one that only the user can read.
func WritePrivate(name string, b []byte) error {
	tmp := fmt.Sprintf("%s.%d", name, os.Getpid())
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(tmp, name)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// OpenURL opens url in the user's browser.
func OpenURL(url string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	return exec.Command(opener, url).Run()
}

var start = time.Now()

// SystemCPU returns the time of all processors of the host, idle time
// included, in nanoseconds, counted from an arbitrary moment: only
// differences are meaningful.
func SystemCPU() uint64 {
	return uint64(time.Since(start)) * uint64(runtime.NumCPU())
}
