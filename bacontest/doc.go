// Package bacontest gives Go tests containers copied from a prepared
// template with bacon's fork: a database is started and seeded once, and
// each test gets a copy of it, with the data, in tens of milliseconds.
//
//	var pg = &bacontest.Template{Name: "pg", Image: "postgres:17-alpine", ...}
//
//	func TestX(t *testing.T) {
//		t.Parallel()
//		db := pg.Fork(t)
//		connect(db.Addr("5432"))
//	}
//
// It needs bacon serve; see [Template] and [Available].
package bacontest
