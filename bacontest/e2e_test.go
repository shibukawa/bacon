package bacontest

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// The end-to-end tests run with BACONTEST_E2E=1 against bacon serve. They
// pull one small image (redis:7-alpine); the rest runs testdata/e2eapp,
// built into an image FROM scratch. BACONTEST_PRESETS=1 also runs the
// presets that pull large images.

const appImage = "bacontest-e2eapp:test"

// app is a template of testdata/e2eapp with a value set in Setup.
var app = &Template{
	Name:  "e2e-app",
	Image: appImage,
	Ports: []string{"8080"},
	Wait:  ForAll(ForLog("listening", 1), ForExec("/app", "ping")),
	Setup: func(ctx context.Context, c *Container) error {
		if err := c.CopyTo(ctx, "/data/note.txt", []byte("from setup"), 0o644); err != nil {
			return err
		}
		_, err := c.MustExec(ctx, "/app", "set", "seed", "hello")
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
	buildApp(t)
}

var (
	appOnce sync.Once
	appErr  error
)

// buildApp builds testdata/e2eapp for Linux and makes appImage of it.
func buildApp(t *testing.T) {
	t.Helper()
	appOnce.Do(func() { appErr = makeApp() })
	if appErr != nil {
		t.Fatal(appErr)
	}
}

func makeApp() error {
	dir, err := os.MkdirTemp("", "e2eapp")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	exe := filepath.Join(dir, "app")
	cmd := exec.Command("go", "build", "-trimpath", "-o", exe, ".")
	cmd.Dir = filepath.Join("testdata", "e2eapp")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("building e2eapp: %v\n%s", err, out)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	var ctx bytes.Buffer
	tw := tar.NewWriter(&ctx)
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{
		{"Dockerfile", 0o644, []byte("FROM scratch\nCOPY app /app\nWORKDIR /data\nENTRYPOINT [\"/app\"]\nCMD [\"serve\"]\n")},
		{"app", 0o755, bin},
	} {
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: f.name, Mode: f.mode, Size: int64(len(f.data))})
		tw.Write(f.data)
	}
	tw.Close()
	c, err := engine()
	if err != nil {
		return err
	}
	res, err := c.send(context.Background(), "POST", "/build", url.Values{"t": {appImage}, "q": {"1"}}, &ctx)
	if err != nil {
		return fmt.Errorf("building the image of e2eapp: %w", err)
	}
	defer res.Body.Close()
	dec := json.NewDecoder(res.Body)
	for {
		var m struct{ Error string }
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if m.Error != "" {
			return fmt.Errorf("building the image of e2eapp: %s", m.Error)
		}
	}
}

// httpGet returns the body of a GET request and its status.
func httpGet(t *testing.T, u string) (string, int) {
	t.Helper()
	res, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b), res.StatusCode
}

func TestE2EForks(t *testing.T) {
	e2e(t)
	ctx := context.Background()
	start := time.Now()
	a := app.Fork(t)
	t.Logf("first fork (with the template if new) took %v", time.Since(start))
	start = time.Now()
	b := app.Fork(t)
	t.Logf("second fork took %v", time.Since(start))

	// What Setup did is in both copies: in memory, in files and copied in.
	base := "http://" + a.Addr("8080")
	if v, code := httpGet(t, base+"/kv/seed"); v != "hello" || code != 200 {
		t.Fatalf("copy a: seed = %q (%d)", v, code)
	}
	if out, err := b.MustExec(ctx, "/app", "get", "seed"); err != nil || out != "hello\n" {
		t.Errorf("copy b: seed = %q, %v", out, err)
	}
	// Changes of one copy are not in the other: memory and files.
	if _, err := a.MustExec(ctx, "/app", "set", "seed", "changed"); err != nil {
		t.Fatal(err)
	}
	if v, _ := httpGet(t, base+"/kv/seed"); v != "changed" {
		t.Errorf("copy a after set: %q", v)
	}
	if v, _ := httpGet(t, "http://"+b.Addr("8080")+"/kv/seed"); v != "hello" {
		t.Errorf("copy b sees the change of a: %q", v)
	}
	if v, _ := httpGet(t, "http://"+b.Addr("8080")+"/kv/journal"); v != "seed=hello\n" {
		t.Errorf("journal of copy b: %q", v)
	}
	// A command that fails is an exit code, not an error.
	r, err := a.Exec(ctx, "/app", "get", "missing")
	if err != nil || r.ExitCode != 1 {
		t.Errorf("get missing: %+v, %v", r, err)
	}
	if _, err := a.MustExec(ctx, "/app", "get", "missing"); err == nil {
		t.Error("MustExec of a failing command did not fail")
	}
	// The output of a copy starts at the fork: it has the set above, not
	// what the template wrote before.
	logs, err := a.Logs(ctx)
	if err != nil || logs != "set seed\n" {
		t.Errorf("logs: %q, %v", logs, err)
	}
	if a.DSN() != "" {
		t.Errorf("DSN of a template without a preset: %q", a.DSN())
	}
}

func TestE2EParallel(t *testing.T) {
	e2e(t)
	for i := range 4 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			c := app.Fork(t)
			if _, err := c.MustExec(context.Background(), "/app", "set", "mine", fmt.Sprint(i)); err != nil {
				t.Fatal(err)
			}
			if v, _ := httpGet(t, "http://"+c.Addr("8080")+"/kv/mine"); v != fmt.Sprint(i) {
				t.Errorf("mine = %q", v)
			}
		})
	}
}

// The copies of a test are gone when it ends; the template stays.
func TestE2ECleanup(t *testing.T) {
	e2e(t)
	var id string
	t.Run("fork", func(t *testing.T) { id = app.Fork(t).ID })
	c, _ := engine()
	if got, _, err := c.state(context.Background(), id); err != nil || got != "" {
		t.Errorf("the copy is still there: %q, %v", got, err)
	}
	if _, running, err := c.state(context.Background(), app.id); err != nil || !running {
		t.Errorf("the template does not run: %v", err)
	}
}

// One preset with a real image: Redis, which is small.
func TestE2ERedis(t *testing.T) {
	e2e(t)
	c := Redis("e2e-redis", RedisOptions{Commands: []string{"testdata/seed.redis"}}).Fork(t)
	addr := strings.TrimSuffix(strings.TrimPrefix(c.DSN(), "redis://"), "/0")
	if got := redisGet(t, addr, "user:2"); got != "bob" {
		t.Errorf("user:2 = %q", got)
	}
}

// redisGet asks redis at addr for key, from this machine.
func redisGet(t *testing.T, addr, key string) string {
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

// presets is e2e for the presets that pull large images.
func presets(t *testing.T) {
	t.Helper()
	if os.Getenv("BACONTEST_PRESETS") == "" {
		t.Skip("set BACONTEST_E2E=1 BACONTEST_PRESETS=1 to run the presets that pull large images")
	}
	e2e(t)
}
