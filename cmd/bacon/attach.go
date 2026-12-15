package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/shibukawa/bacon/internal/apisock"
)

// hijack sends a request after which the connection carries the streams of
// a process (attach, exec start).
func (e *engine) hijack(method, path string, body any) (net.Conn, *bufio.Reader, error) {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return nil, nil, err
		}
	}
	conn, err := apisock.Dial(context.Background(), e.Host)
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", method, path, len(b))
	conn.Write(b)
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols && res.StatusCode != http.StatusOK {
		defer conn.Close()
		var a struct {
			Message string `json:"message"`
		}
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if json.Unmarshal(msg, &a) != nil || a.Message == "" {
			a.Message = res.Status
		}
		return nil, nil, &httpError{res.StatusCode, a.Message}
	}
	return conn, br, nil
}

// demux copies the frames of a stream without a TTY to stdout and stderr.
func demux(r io.Reader, stdout, stderr io.Writer) error {
	var h [8]byte
	for {
		if _, err := io.ReadFull(r, h[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(h[4:]))); err != nil {
			return err
		}
	}
}

// copyOutput copies the output of a process from r until it ends.
func copyOutput(r io.Reader, tty bool) error {
	if tty {
		_, err := io.Copy(os.Stdout, r)
		return err
	}
	return demux(r, os.Stdout, os.Stderr)
}

// copyInput sends stdin to the process and then ends its input.
func copyInput(conn net.Conn) {
	io.Copy(conn, os.Stdin)
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}

// rawTerminal puts the terminal into raw mode, if stdin is one, and returns
// what restores it.
func rawTerminal() func() {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return func() {}
	}
	st, err := term.MakeRaw(fd)
	if err != nil {
		return func() {}
	}
	enableVTOutput()
	return func() { term.Restore(fd, st) }
}

// terminalSize returns the size of the terminal on stdout.
func terminalSize() (rows, cols uint, ok bool) {
	w, h, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		return 0, 0, false
	}
	return uint(h), uint(w), true
}

// followSize resizes the TTY of a process whenever the terminal changes, until
// done is closed. resize gets the path of the resize request.
func (e *engine) followSize(path string, done <-chan struct{}) {
	var lastR, lastC uint
	for {
		if r, c, ok := terminalSize(); ok && (r != lastR || c != lastC) {
			lastR, lastC = r, c
			e.do("POST", fmt.Sprintf("%s?h=%d&w=%d", path, r, c), nil, nil)
		}
		select {
		case <-done:
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}
