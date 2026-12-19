package apisock

import (
	"context"
	"io"
	"testing"
	"time"
)

// The end of a client's input must reach the server while the connection
// stays open for the output, as docker exec -i needs it.
func TestPipeCloseWrite(t *testing.T) {
	addr := Default(t.TempDir())
	l, err := listenPipe(addr[len("npipe://"):])
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		in, _ := io.ReadAll(c)
		c.Write(append([]byte("got "), in...))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := dialPipe(ctx, addr[len("npipe://"):])
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("input")); err != nil {
		t.Fatal(err)
	}
	cw, ok := c.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("the connection has no CloseWrite")
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(c)
	if err != nil || string(out) != "got input" {
		t.Fatalf("read %q, %v", out, err)
	}
}
