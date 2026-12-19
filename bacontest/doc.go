// Package bacontest gives Go tests containers copied from a prepared
// template with bacon's fork: a database is started and seeded once, and
// each test gets a copy of it, with the data, in tens of milliseconds.
//
//	var pg = bacontest.Postgres("pg", bacontest.PostgresOptions{SQL: []string{"testdata/seed.sql"}})
//
//	func TestX(t *testing.T) {
//		t.Parallel()
//		db := pg.Fork(t)
//		connect(db.DSN())
//	}
//
// It needs bacon serve; see [Template] and [Available].
package bacontest
