package bacontest

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

func TestPresetsFake(t *testing.T) {
	f := newFake(t)
	var ran []string
	f.output = "database system is ready to accept connections\ndatabase system is ready to accept connections\n"
	f.exec = func(c *fakeCtr, cmd []string) (int, string) {
		ran = append(ran, strings.Join(cmd, " "))
		return 0, ""
	}
	pg := Postgres("pg", PostgresOptions{Password: "p@ss word", Database: "app", SQL: []string{"testdata/seed.sql"}})
	c := pg.Fork(t)
	u, err := url.Parse(c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	if pw, _ := u.User.Password(); pw != "p@ss word" || u.User.Username() != "postgres" || u.Host != c.Addr("5432") || u.Path != "/app" {
		t.Errorf("DSN %s", c.DSN())
	}
	if !strings.Contains(strings.Join(ran, "\n"), `psql -v ON_ERROR_STOP=1 -q -U "$POSTGRES_USER" -d "$POSTGRES_DB" -f /tmp/bacontest-0.sql`) {
		t.Errorf("commands: %q", ran)
	}
	f.mu.Lock()
	for _, x := range f.ctrs {
		if x.ForkedOf == "" && x.Files["/tmp/bacontest-0.sql"] == "" {
			t.Error("the seed is not in the template")
		}
	}
	f.mu.Unlock()

	f.output = "/usr/sbin/mysqld: ready for connections. Version: '8.4'  port: 3306\n"
	my := MySQL("my", MySQLOptions{})
	if c := my.Fork(t); c.DSN() != "root:mysql@tcp("+c.Addr("3306")+")/test" {
		t.Errorf("DSN %s", c.DSN())
	}
	if c := Redis("r", RedisOptions{}).Fork(t); c.DSN() != "redis://"+c.Addr("6379")+"/0" {
		t.Errorf("DSN %s", c.DSN())
	}
	plain := &Template{Name: "plain", Image: "img"}
	if c := plain.Fork(t); c.DSN() != "" {
		t.Errorf("DSN of a template without a preset: %q", c.DSN())
	}
}

func TestRedisSeedError(t *testing.T) {
	f := newFake(t)
	f.exec = func(c *fakeCtr, cmd []string) (int, string) {
		if cmd[0] == "sh" {
			return 0, "ERR wrong number of arguments for 'set' command\n"
		}
		return 0, "PONG"
	}
	_, err := Redis("r", RedisOptions{Commands: []string{"testdata/bad.redis"}}).ForkContext(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "wrong number of arguments") {
		t.Errorf("error %v", err)
	}
}

func TestE2EPresets(t *testing.T) {
	e2e(t)
	ctx := context.Background()
	t.Run("postgres", func(t *testing.T) {
		t.Parallel()
		c := Postgres("e2e-pg", PostgresOptions{Database: "app", SQL: []string{"testdata/seed.sql"}}).Fork(t)
		out, err := c.MustExec(ctx, "psql", "-U", "postgres", "-d", "app", "-tAc", "select name from users order by id")
		if err != nil || out != "alice\nbob\n" {
			t.Errorf("users: %q, %v", out, err)
		}
		if !strings.HasPrefix(c.DSN(), "postgres://postgres:postgres@127.0.0.1:") {
			t.Errorf("DSN %s", c.DSN())
		}
	})
	t.Run("mysql", func(t *testing.T) {
		t.Parallel()
		c := MySQL("e2e-mysql", MySQLOptions{SQL: []string{"testdata/seed.sql"}}).Fork(t)
		out, err := c.MustExec(ctx, "sh", "-c", `mysql -uroot -p"$MYSQL_ROOT_PASSWORD" -N test -e 'select name from users order by id'`)
		if err != nil || out != "alice\nbob\n" {
			t.Errorf("users: %q, %v", out, err)
		}
	})
	t.Run("redis", func(t *testing.T) {
		t.Parallel()
		c := Redis("e2e-redis-preset", RedisOptions{Commands: []string{"testdata/seed.redis"}}).Fork(t)
		if got := get(t, strings.TrimSuffix(strings.TrimPrefix(c.DSN(), "redis://"), "/0"), "user:2"); got != "bob" {
			t.Errorf("user:2 = %q", got)
		}
	})
}
