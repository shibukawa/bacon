package bacontest

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// redis is a template for the end-to-end tests, which run with
// BACONTEST_E2E=1 against bacon serve.
var redis = &Template{
	Name:  "e2e-redis",
	Image: "redis:7-alpine",
	Ports: []string{"6379"},
	Wait:  ForExec("redis-cli", "ping"),
	Setup: func(ctx context.Context, c *Container) error {
		_, err := c.MustExec(ctx, "redis-cli", "set", "seed", "hello")
		return err
	},
}

func e2e(t *testing.T) {
	t.Helper()
	if os.Getenv("BACONTEST_E2E") == "" {
		t.Skip("set BACONTEST_E2E=1 to run against bacon serve")
	}
	if err := Available(); err != nil {
		t.Fatal(err)
	}
}

// get asks redis at addr for key, from this machine.
func get(t *testing.T, addr, key string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "*2\r\n$3\r\nGET\r\n$%d\r\n%s\r\n", len(key), key)
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if line == "$-1\r\n" {
		return ""
	}
	val, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(val, "\r\n")
}

func TestE2EForks(t *testing.T) {
	e2e(t)
	ctx := context.Background()
	start := time.Now()
	a := redis.Fork(t)
	t.Logf("first fork (with the template if new) took %v", time.Since(start))
	start = time.Now()
	b := redis.Fork(t)
	t.Logf("second fork took %v", time.Since(start))
	if got := get(t, a.Addr("6379"), "seed"); got != "hello" {
		t.Fatalf("copy a: seed = %q", got)
	}
	if _, err := a.MustExec(ctx, "redis-cli", "set", "seed", "changed"); err != nil {
		t.Fatal(err)
	}
	if got := get(t, a.Addr("6379"), "seed"); got != "changed" {
		t.Errorf("copy a after set: %q", got)
	}
	if got := get(t, b.Addr("6379"), "seed"); got != "hello" {
		t.Errorf("copy b sees the change of a: %q", got)
	}
}

func TestE2EParallel(t *testing.T) {
	e2e(t)
	for i := range 4 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			c := redis.Fork(t)
			if _, err := c.MustExec(context.Background(), "redis-cli", "set", "mine", fmt.Sprint(i)); err != nil {
				t.Fatal(err)
			}
			if got := get(t, c.Addr("6379"), "mine"); got != fmt.Sprint(i) {
				t.Errorf("mine = %q", got)
			}
		})
	}
}
