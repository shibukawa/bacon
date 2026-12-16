package bacontest_test

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/shibukawa/bacon/bacontest"
)

// pg is PostgreSQL with the schema and the data of the tests. It starts and
// loads seed.sql once; each test gets a copy of it in tens of milliseconds.
var pg = bacontest.Postgres("example-pg", bacontest.PostgresOptions{
	SQL: []string{"testdata/seed.sql"},
})

func TestUsers(t *testing.T) {
	if os.Getenv("BACONTEST_E2E") == "" {
		t.Skip("set BACONTEST_E2E=1 to run against bacon serve")
	}
	t.Parallel()
	db := pg.Fork(t)
	_ = db.DSN() // postgres://postgres:postgres@127.0.0.1:PORT/postgres?sslmode=disable, for any driver
	if _, err := db.MustExec(t.Context(), "psql", "-U", "postgres", "-c", "delete from users"); err != nil {
		t.Fatal(err)
	}
	out, err := db.MustExec(t.Context(), "psql", "-U", "postgres", "-tAc", "select count(*) from users")
	if err != nil {
		t.Fatal(err)
	}
	if out != "0\n" {
		t.Errorf("count after delete: %q", out)
	}
}

func TestUsersStillThere(t *testing.T) {
	if os.Getenv("BACONTEST_E2E") == "" {
		t.Skip("set BACONTEST_E2E=1 to run against bacon serve")
	}
	t.Parallel()
	db := pg.Fork(t) // a copy of the template, not of the other test's copy
	out, err := db.MustExec(t.Context(), "psql", "-U", "postgres", "-tAc", "select count(*) from users")
	if err != nil {
		t.Fatal(err)
	}
	if out != "2\n" {
		t.Errorf("count: %q", out)
	}
}

const s3sign = `curl -fsS --aws-sigv4 aws:amz:us-east-1:s3 --user "$RUSTFS_ACCESS_KEY:$RUSTFS_SECRET_KEY" `

// s3 is S3-compatible storage (RustFS) with a bucket and an object.
var s3 = &bacontest.Template{
	Name:  "example-s3",
	Image: "rustfs/rustfs",
	Env:   map[string]string{"RUSTFS_ACCESS_KEY": "test", "RUSTFS_SECRET_KEY": "testtest"},
	Ports: []string{"9000"},
	Wait:  bacontest.ForExec("curl", "-fs", "http://127.0.0.1:9000/health"),
	Setup: func(ctx context.Context, c *bacontest.Container) error {
		_, err := c.MustExec(ctx, "sh", "-c", s3sign+"-X PUT http://127.0.0.1:9000/fixtures && "+
			"echo hello > /tmp/hello.txt && "+s3sign+"-T /tmp/hello.txt http://127.0.0.1:9000/fixtures/hello.txt")
		return err
	},
}

func TestObjects(t *testing.T) {
	if os.Getenv("BACONTEST_E2E") == "" {
		t.Skip("set BACONTEST_E2E=1 to run against bacon serve")
	}
	c := s3.Fork(t)
	// A client of the test would use the endpoint "http://" + c.Addr("9000").
	res, err := http.Get("http://" + c.Addr("9000") + "/health")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	out, err := c.MustExec(t.Context(), "sh", "-c", s3sign+"http://127.0.0.1:9000/fixtures/hello.txt")
	if err != nil || out != "hello\n" {
		t.Errorf("object: %q, %v", out, err)
	}
}
