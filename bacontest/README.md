# bacontest

Containers for Go tests, copied from a prepared template with
[bacon fork](../README.md#forking-running-containers). A database that takes seconds to start
and seed is started and seeded once; each test gets a copy of it, with the data, in tens of
milliseconds, and can change it without affecting the other tests, which can run in parallel.

```
go get github.com/shibukawa/bacon/bacontest
```

It needs bacon (`bacon serve`), not Docker: Docker cannot copy a running container. It has no
dependencies but the Go standard library (and go-winio on Windows).

```go
var pg = &bacontest.Template{
	Name:  "myapp-pg",
	Image: "postgres:17-alpine",
	Env:   map[string]string{"POSTGRES_PASSWORD": "pw"},
	Ports: []string{"5432"},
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
	t.Parallel()
	db := pg.Fork(t) // removed when the test ends
	conn, err := pgx.Connect(t.Context(), "postgres://postgres:pw@"+db.Addr("5432")+"/postgres")
	// ...
}
```

[example_test.go](example_test.go) is this example as a test.

## Templates

- The template is made when the first test forks it: the image is pulled if needed, the
  container is started, `Wait` waits for the program, and `Setup` prepares it.
- It is **kept** after the tests, as a running container named `bacontest-NAME-KEY`, and used
  again by the next run of the tests and by the tests of other packages. The key is a hash of
  the image (its ID, so a newer `:latest` counts), the command, the environment, the contents
  of the `Inputs` files, and `Version`: change `Version` when you change `Setup`. A template of
  the same name with another key is removed when the new one is ready.
- Test processes that start at the same time (as `go test ./...` runs packages) make it once:
  the others wait for it.
- Its writable layer is in memory unless `OnDisk` is set, which makes copies faster.
- If bacon serve ended, the template is gone and is made again.
- `bacontest.Prune(ctx)` removes the templates and leftover copies, as does
  `docker rm -f $(docker ps -aq --filter label=bacontest.template)`.

A kept template uses the memory of a running database. A `bacon serve` that bacon started in
the background does not end while it runs.

## Copies

`Fork(t)` returns a `*Container`. `Addr("5432")` is the `127.0.0.1:PORT` on which the copy's
port is published, on a free port. `Exec`, `MustExec`, `CopyTo` and `Logs` work in the
container. The copy is removed when the test ends; `ForkContext` makes one outside of a test,
for the caller to `Remove`.

A copy continues from the template's state, so it needs no waiting. Connections to the
template's programs from outside are not carried over.

## Finding bacon serve

In this order: `BACON_HOST`, `DOCKER_HOST` (if it is bacon), the running `bacon serve` of
`BACON_HOME` (`serve.json`), and else `bacon` on `PATH` is run to start one. Tests that should be
skipped without bacon can check `bacontest.Available()`.

## Tests

`go test ./...` runs the tests against a fake of the Engine API. With `BACONTEST_E2E=1` they
also run against bacon serve (redis and PostgreSQL images).
