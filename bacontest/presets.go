package bacontest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"
)

// The presets return templates of common servers with what tests want:
// waits that know when the server is ready, seed files loaded in Setup,
// [Container.DSN] for connecting, and settings that trade durability for
// speed (no fsync), as the copies are thrown away. The returned *Template
// can be changed further before the first Fork.
//
// Like all templates, their data is in memory: the writable layer of the
// container is (unless OnDisk), and the images' data directories are in it.

// PostgresOptions configures [Postgres]. The zero value works.
type PostgresOptions struct {
	Image    string // "postgres:17-alpine" if empty
	User     string // "postgres" if empty
	Password string // "postgres" if empty
	Database string // the user's name if empty
	// SQL are files run in order with psql, stopping at the first error.
	SQL []string
	// Setup runs after the SQL files, for more preparation.
	Setup func(ctx context.Context, c *Container) error
	// Version is Template.Version: change it when Setup changes.
	Version string
}

// Postgres returns a template of PostgreSQL. [Container.DSN] of a copy is
// postgres://USER:PASSWORD@127.0.0.1:PORT/DATABASE?sslmode=disable, for
// pgx, lib/pq and psql.
func Postgres(name string, o PostgresOptions) *Template {
	o.Image = or(o.Image, "postgres:17-alpine")
	o.User = or(o.User, "postgres")
	o.Password = or(o.Password, "postgres")
	o.Database = or(o.Database, o.User)
	return &Template{
		Name:  name,
		Image: o.Image,
		Env:   map[string]string{"POSTGRES_USER": o.User, "POSTGRES_PASSWORD": o.Password, "POSTGRES_DB": o.Database},
		Cmd:   []string{"postgres", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off"},
		Ports: []string{"5432"},
		// The image's entrypoint starts PostgreSQL twice: to initialize the
		// database, and then for good.
		Wait: ForAll(
			ForLog("database system is ready to accept connections", 2),
			ForExec("pg_isready", "-h", "127.0.0.1", "-U", o.User, "-d", o.Database),
		),
		Setup:   seedFiles(o.SQL, ".sql", `psql -v ON_ERROR_STOP=1 -q -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f %s`, nil, o.Setup),
		Inputs:  o.SQL,
		Version: o.Version,
		dsn: func(c *Container) string {
			u := url.URL{Scheme: "postgres", User: url.UserPassword(o.User, o.Password), Host: c.Addr("5432"), Path: "/" + o.Database, RawQuery: "sslmode=disable"}
			return u.String()
		},
	}
}

// MySQLOptions configures [MySQL]. The zero value works.
type MySQLOptions struct {
	Image    string // "mysql:8.4" if empty; MariaDB images work too
	Password string // of root; "mysql" if empty
	Database string // "test" if empty
	// SQL are files run in order with the mysql client, stopping at the
	// first error.
	SQL     []string
	Setup   func(ctx context.Context, c *Container) error
	Version string
}

// MySQL returns a template of MySQL, as root. [Container.DSN] of a copy is
// root:PASSWORD@tcp(127.0.0.1:PORT)/DATABASE, the form of
// github.com/go-sql-driver/mysql.
func MySQL(name string, o MySQLOptions) *Template {
	o.Image = or(o.Image, "mysql:8.4")
	o.Password = or(o.Password, "mysql")
	o.Database = or(o.Database, "test")
	return &Template{
		Name:  name,
		Image: o.Image,
		Env: map[string]string{
			"MYSQL_ROOT_PASSWORD": o.Password, "MYSQL_DATABASE": o.Database,
			"MARIADB_ROOT_PASSWORD": o.Password, "MARIADB_DATABASE": o.Database,
		},
		// bacon has no native AIO; the rest skips writing for durability.
		Cmd:   []string{"--innodb-use-native-aio=0", "--innodb-flush-log-at-trx-commit=0", "--innodb-doublewrite=0", "--sync-binlog=0", "--skip-log-bin"},
		Ports: []string{"3306"},
		// The entrypoint starts a server without a port to initialize.
		Wait: ForAll(
			ForLog(`ready for connections.*port: 3306`, 1),
			ForExec("sh", "-c", `mysqladmin ping -h127.0.0.1 -uroot -p"$MYSQL_ROOT_PASSWORD" --silent || mariadb-admin ping -h127.0.0.1 -uroot -p"$MYSQL_ROOT_PASSWORD" --silent`),
		),
		Setup:   seedFiles(o.SQL, ".sql", `mysql -uroot -p"$MYSQL_ROOT_PASSWORD" "$MYSQL_DATABASE" < %s`, nil, o.Setup),
		Inputs:  o.SQL,
		Version: o.Version,
		dsn: func(c *Container) string {
			return fmt.Sprintf("root:%s@tcp(%s)/%s", o.Password, c.Addr("3306"), o.Database)
		},
	}
}

// RedisOptions configures [Redis]. The zero value works.
type RedisOptions struct {
	Image string // "redis:7-alpine" if empty; Valkey images work too
	// Commands are files of redis-cli commands, one per line, such as
	// "SET user:1 alice", run in order. A command that fails stops Setup.
	Commands []string
	Setup    func(ctx context.Context, c *Container) error
	Version  string
}

// Redis returns a template of Redis. [Container.DSN] of a copy is
// redis://127.0.0.1:PORT/0.
func Redis(name string, o RedisOptions) *Template {
	o.Image = or(o.Image, "redis:7-alpine")
	failed := func(out string) error {
		for line := range strings.Lines(out) {
			if strings.HasPrefix(line, "ERR ") || strings.HasPrefix(line, "WRONGTYPE ") || strings.HasPrefix(line, "(error)") {
				return fmt.Errorf("redis: %s", strings.TrimSpace(line))
			}
		}
		return nil
	}
	return &Template{
		Name:  name,
		Image: o.Image,
		// Nothing is written to disk.
		Cmd:     []string{"redis-server", "--save", "", "--appendonly", "no"},
		Ports:   []string{"6379"},
		Wait:    ForExec("redis-cli", "ping"),
		Setup:   seedFiles(o.Commands, ".redis", `redis-cli < %s`, failed, o.Setup),
		Inputs:  o.Commands,
		Version: o.Version,
		dsn:     func(c *Container) string { return "redis://" + c.Addr("6379") + "/0" },
	}
}

// seedFiles returns a Setup that copies files into the container and runs
// the shell command cmd (with %s for the copy) for each, then more.
// check, if not nil, finds errors in output of commands that exit with 0.
func seedFiles(files []string, ext, cmd string, check func(string) error, more func(context.Context, *Container) error) func(context.Context, *Container) error {
	return func(ctx context.Context, c *Container) error {
		for i, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			p := path.Join("/tmp", fmt.Sprintf("bacontest-%d%s", i, ext))
			if err := c.CopyTo(ctx, p, b, 0o644); err != nil {
				return err
			}
			r, err := c.Exec(ctx, "sh", "-c", fmt.Sprintf(cmd, p))
			if err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			if r.ExitCode != 0 {
				return fmt.Errorf("%s: exit code %d: %s", f, r.ExitCode, strings.TrimSpace(r.Stderr+r.Stdout))
			}
			if check != nil {
				if err := check(r.Stdout + r.Stderr); err != nil {
					return fmt.Errorf("%s: %w", f, err)
				}
			}
		}
		if more != nil {
			return more(ctx, c)
		}
		return nil
	}
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
