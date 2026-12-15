package bacontest_test

import (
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
