package bacontest_test

import (
	"context"
	"os"
	"testing"

	"github.com/shibukawa/bacon/bacontest"
)

// pg is PostgreSQL with the schema and the data of the tests. It starts and
// loads seed.sql once; each test gets a copy of it in tens of milliseconds.
var pg = &bacontest.Template{
	Name:  "example-pg",
	Image: "postgres:17-alpine",
	Env:   map[string]string{"POSTGRES_PASSWORD": "pw"},
	Ports: []string{"5432"},
	// The image starts PostgreSQL twice: to initialize, and then for good.
	Wait: bacontest.ForAll(
		bacontest.ForLog("database system is ready to accept connections", 2),
		bacontest.ForExec("pg_isready", "-h", "127.0.0.1", "-U", "postgres"),
	),
	Setup: func(ctx context.Context, c *bacontest.Container) error {
		seed, err := os.ReadFile("testdata/seed.sql")
		if err != nil {
			return err
		}
		if err := c.CopyTo(ctx, "/tmp/seed.sql", seed, 0o644); err != nil {
			return err
		}
		_, err = c.MustExec(ctx, "psql", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-f", "/tmp/seed.sql")
		return err
	},
	Inputs: []string{"testdata/seed.sql"},
}

func TestUsers(t *testing.T) {
	if os.Getenv("BACONTEST_E2E") == "" {
		t.Skip("set BACONTEST_E2E=1 to run against bacon serve")
	}
	t.Parallel()
	db := pg.Fork(t)
	// Connect with any driver: "postgres://postgres:pw@" + db.Addr("5432") + "/postgres".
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
