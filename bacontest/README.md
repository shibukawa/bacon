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
var pg = bacontest.Postgres("myapp-pg", bacontest.PostgresOptions{
	SQL: []string{"testdata/schema.sql", "testdata/seed.sql"},
})

func TestUsers(t *testing.T) {
	t.Parallel()
	db := pg.Fork(t) // removed when the test ends
	conn, err := pgx.Connect(t.Context(), db.DSN())
	// ...
}
```

[example_test.go](example_test.go) is this example as a test.

## Presets

| Preset | Image (default) | Seed | `DSN()` |
|---|---|---|---|
| `Postgres(name, PostgresOptions{...})` | `postgres:17-alpine` | `SQL` files, with psql | `postgres://USER:PASSWORD@127.0.0.1:PORT/DB?sslmode=disable` |
| `MySQL(name, MySQLOptions{...})` | `mysql:8.4` (MariaDB works too) | `SQL` files, with mysql | `root:PASSWORD@tcp(127.0.0.1:PORT)/DB` (go-sql-driver/mysql) |
| `Redis(name, RedisOptions{...})` | `redis:7-alpine` (Valkey works too) | `Commands` files, one redis-cli command per line | `redis://127.0.0.1:PORT/0` |
| `S3(name, S3Options{...})` | `rustfs/rustfs` ([RustFS](https://github.com/rustfs/rustfs)) | `Buckets`, and `Objects`: local files by `BUCKET/KEY` | `http://127.0.0.1:PORT`, the endpoint (path-style) |

They know when the server is ready (PostgreSQL and MySQL start twice when they initialize),
load the seed files in order and stop at the first error, and leave out writing for durability:
PostgreSQL runs with `fsync`, `synchronous_commit` and `full_page_writes` off, MySQL without
flushing the log at commit, the doublewrite buffer and the binary log, and Redis without
snapshots or the append-only file. The seed files are inputs of the key, so changing one makes a
new template; `Setup` in the options runs after them (change `Version` with it). The options
default to `postgres`/`postgres`, `root`/`mysql` with database `test`, and the S3 keys
`test`/`testtest` with region `us-east-1`. A preset returns a `*Template` that can be changed
before the first fork.

For S3 with the AWS SDK for Go:

```go
var store = bacontest.S3("myapp-s3", bacontest.S3Options{
	Objects: map[string]string{"fixtures/users.csv": "testdata/users.csv"},
})

func TestImport(t *testing.T) {
	c := store.Fork(t)
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(c.DSN()), UsePathStyle: true, Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("test", "testtest", ""),
	})
	// ...
}
```

For other servers, fill a `Template` yourself: `Image`, `Env`, `Cmd`, `Ports`, a `Wait` for
when it is ready (`ForLog`, `ForExec`), and `Setup` with `Exec` and `CopyTo`. The presets in
[presets.go](presets.go) are examples.

## Storage in memory

The writable layer of templates and copies is in memory (`bacon.memfs`), so everything the server
writes, including the data directories that images declare as `VOLUME` (which bacon keeps in the
writable layer), is in memory: no disk I/O, and copies are made faster. `OnDisk: true` puts it in
files instead, for data larger than memory. With the presets turning off fsync as well, writes in
tests cost what the server's own work costs.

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
template's programs from outside are not carried over, and the output of a copy (`Logs`) starts at
the fork.

## Finding bacon serve

In this order: `BACON_HOST`, `DOCKER_HOST` (if it is bacon), the running `bacon serve` of
`BACON_HOME` (`serve.json`), and else `bacon` on `PATH` is run to start one. Tests that should be
skipped without bacon can check `bacontest.Available()`.

## Tests

`go test ./...` runs the tests against a fake of the Engine API. With `BACONTEST_E2E=1` they
also run against bacon serve: a small Go server ([testdata/e2eapp](testdata/e2eapp)) built into an
image `FROM scratch`, and the Redis preset, the only image that they pull. `BACONTEST_PRESETS=1`
adds the PostgreSQL, MySQL and S3 presets and the examples, which pull larger images.
