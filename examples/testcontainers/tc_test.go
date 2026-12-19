// Package testcontainers checks that testcontainers-go works with bacon serve.
// Run it with DOCKER_HOST set to bacon serve; see README.md.
package testcontainers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

func ping(t *testing.T, ctx context.Context, c testcontainers.Container) {
	t.Helper()
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "6379/tcp")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port.Port()), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(conn, "PING\r\n")
	b := make([]byte, 7)
	if _, err := io.ReadFull(conn, b); err != nil || string(b) != "+PONG\r\n" {
		t.Fatalf("PING: %q, %v", b, err)
	}
}

func TestRedis(t *testing.T) {
	ctx := context.Background()
	for _, w := range []struct {
		name string
		s    wait.Strategy
	}{
		{"log", wait.ForLog("Ready to accept connections")},
		{"port", wait.ForListeningPort("6379/tcp")},
		{"exec", wait.ForExec([]string{"redis-cli", "ping"}).WithResponseMatcher(func(r io.Reader) bool {
			b, _ := io.ReadAll(r)
			return bytes.Contains(b, []byte("PONG"))
		})},
	} {
		t.Run(w.name, func(t *testing.T) {
			c, err := testcontainers.Run(ctx, "redis:alpine",
				testcontainers.WithExposedPorts("6379/tcp"),
				testcontainers.WithWaitStrategyAndDeadline(60*time.Second, w.s),
			)
			testcontainers.CleanupContainer(t, c)
			if err != nil {
				t.Fatal(err)
			}
			ping(t, ctx, c)
		})
	}
}

func TestFilesAndExec(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.Run(ctx, "redis:alpine",
		testcontainers.WithExposedPorts("6379/tcp"),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader: strings.NewReader("hello\n"), ContainerFilePath: "/data/greeting.txt", FileMode: 0o644,
		}),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
	)
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CopyToContainer(ctx, []byte("second\n"), "/data/second.txt", 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, err := c.Exec(ctx, []string{"cat", "/data/greeting.txt", "/data/second.txt"}, tcexec.Multiplexed())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(out)
	if code != 0 || !strings.Contains(string(b), "hello\nsecond\n") {
		t.Errorf("exec: %d %q", code, b)
	}
	r, err := c.CopyFileFromContainer(ctx, "/data/greeting.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(r)
	r.Close()
	if string(b) != "hello\n" {
		t.Errorf("copy from: %q", b)
	}
	logs, err := c.Logs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(logs)
	if !bytes.Contains(b, []byte("Ready to accept connections")) {
		t.Errorf("logs: %q", b)
	}
}

func TestHTTPWait(t *testing.T) {
	ctx := context.Background()
	c, err := testcontainers.Run(ctx, "nginx:alpine",
		testcontainers.WithExposedPorts("80/tcp"),
		testcontainers.WithWaitStrategyAndDeadline(60*time.Second,
			wait.ForHTTP("/").WithPort("80/tcp").WithStatusCodeMatcher(func(s int) bool { return s == 200 })),
	)
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
}

func TestNetwork(t *testing.T) {
	ctx := context.Background()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupNetwork(t, nw)
	c, err := testcontainers.Run(ctx, "redis:alpine",
		network.WithNetwork([]string{"cache"}, nw),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections")),
	)
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := testcontainers.Run(ctx, "redis:alpine",
		network.WithNetwork(nil, nw),
		testcontainers.WithCmd("redis-cli", "-h", "cache", "ping"),
		testcontainers.WithWaitStrategy(wait.ForExit()),
	)
	testcontainers.CleanupContainer(t, cli)
	if err != nil {
		t.Fatal(err)
	}
	logs, _ := cli.Logs(ctx)
	b, _ := io.ReadAll(logs)
	if !bytes.Contains(b, []byte("PONG")) {
		t.Errorf("redis-cli: %q", b)
	}
}
