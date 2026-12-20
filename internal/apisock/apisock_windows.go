package apisock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"path/filepath"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// Socket is where a socket of the Engine API for the store root would be
// (Windows uses a pipe).
func Socket(root string) string { return filepath.Join(root, "docker.sock") }

// Default returns the address of the Engine API for BACON_HOME root: a named
// pipe, which is what the docker command knows on Windows. Its name comes
// from root, so that each BACON_HOME has its own.
func Default(root string) string {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	sum := sha256.Sum256([]byte(strings.ToLower(root)))
	return "npipe:////./pipe/bacon-" + hex.EncodeToString(sum[:6])
}

// pipePath turns //./pipe/NAME into \\.\pipe\NAME.
func pipePath(addr string) string { return strings.ReplaceAll(addr, "/", `\`) }

func listenPipe(addr string) (net.Listener, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	// Only the user: the API can start containers with any of their files.
	return winio.ListenPipe(pipePath(addr), &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + user.User.Sid.String() + ")",
		// Only such pipes have CloseWrite, which tells the other side that the
		// input of attach and exec has ended.
		MessageMode: true,
	})
}

func dialPipe(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, pipePath(addr))
}

func listenUnix(path string) (net.Listener, error) {
	return nil, errors.New("use a named pipe (npipe://) on Windows")
}
