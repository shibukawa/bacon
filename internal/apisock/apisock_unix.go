//go:build !windows

package apisock

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/internal/home"
)

// Default returns the address of the Engine API for the store root.
func Default(root string) string { return "unix://" + Socket(root) }

// Socket is the path of the Engine API's socket for the store root.
func Socket(root string) string { return filepath.Join(home.SocketDir(root), "docker.sock") }

func listenUnix(path string) (net.Listener, error) {
	// A socket file outlives a process that was killed. Take it over unless
	// someone still answers on it.
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode().Type() != os.ModeSocket {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if c, err := net.Dial("unix", path); err == nil {
			c.Close()
			return nil, fmt.Errorf("%s: %w", path, errInUse)
		}
		os.Remove(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// Only the user: the API can start containers with any of their files.
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

var errInUse = errors.New("another bacon serve takes requests there")

func listenPipe(string) (net.Listener, error) {
	return nil, errors.New("named pipes are only on Windows")
}

func dialPipe(context.Context, string) (net.Conn, error) {
	return nil, errors.New("named pipes are only on Windows")
}
