package kernel

import (
	"fmt"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// TestSetRange splits and merges the record locks of an owner as Linux does,
// leaving those of others alone.
func TestSetRange(t *testing.T) {
	a, b := &FDTable{}, &FDTable{}
	l := &inodeLocks{}
	show := func() string {
		s := ""
		for _, r := range l.ranges {
			o := "a"
			if r.owner == b {
				o = "b"
			}
			k := "r"
			if r.write {
				k = "w"
			}
			end := fmt.Sprint(r.end)
			if r.end == offsetMax {
				end = "max"
			}
			s += fmt.Sprintf("%s%s%d-%s ", o, k, r.start, end)
		}
		return s
	}
	steps := []struct {
		owner      *FDTable
		typ        int
		start, end int64
		want       string
		freed      bool
	}{
		{a, F_WRLCK, 0, 9, "aw0-9 ", false},
		{b, F_RDLCK, 20, 29, "aw0-9 br20-29 ", false},
		{a, F_WRLCK, 10, 14, "aw0-14 br20-29 ", false},              // adjacent: merged
		{a, F_RDLCK, 3, 5, "aw0-2 ar3-5 aw6-14 br20-29 ", true},     // split
		{a, F_UNLCK, 6, 7, "aw0-2 ar3-5 aw8-14 br20-29 ", true},     // a hole
		{a, F_RDLCK, 0, 2, "ar0-5 aw8-14 br20-29 ", true},           // merged with the read lock
		{a, F_WRLCK, 4, offsetMax, "ar0-3 aw4-max br20-29 ", false}, // over all of a's after 4
		{a, F_UNLCK, 0, offsetMax, "br20-29 ", true},
		{b, F_UNLCK, 25, 25, "br20-24 br26-29 ", true},
	}
	for i, s := range steps {
		freed := l.setRange(s.owner, s.typ, s.start, s.end, 1)
		if got := show(); got != s.want || freed != s.freed {
			t.Fatalf("step %d: %q freed %v, want %q freed %v", i, got, freed, s.want, s.freed)
		}
	}
	if c := l.conflict(a, false, 0, 100); c != nil {
		t.Errorf("read locks conflict with a read lock: %+v", c)
	}
	if c := l.conflict(a, true, 0, 100); c == nil || c.start != 20 {
		t.Errorf("conflict = %+v, want b's lock at 20", c)
	}
	if c := l.conflict(b, true, 0, 100); c != nil {
		t.Errorf("own locks conflict: %+v", c)
	}
}

func TestLockRange(t *testing.T) {
	f := &File{Off: 100}
	for _, c := range []struct {
		whence        int16
		start, length int64
		wantS, wantE  int64
		wantErr       error
	}{
		{0, 10, 5, 10, 14, nil},
		{0, 10, 0, 10, offsetMax, nil},
		{1, -10, 5, 90, 94, nil},
		{1, 0, -5, 95, 99, nil},
		{0, 3, -5, 0, 0, EINVAL},
		{0, -1, 1, 0, 0, EINVAL},
		{0, offsetMax, 2, 0, 0, EOVERFLOW},
		{3, 0, 1, 0, 0, EINVAL},
	} {
		s, e, err := lockRange(f, c.whence, c.start, c.length)
		if err != c.wantErr || err == nil && (s != c.wantS || e != c.wantE) {
			t.Errorf("lockRange(%d, %d, %d) = %d, %d, %v; want %d, %d, %v", c.whence, c.start, c.length, s, e, err, c.wantS, c.wantE, c.wantErr)
		}
	}
}

// TestHostUnion checks what the host holds for the record locks of several
// owners (unionOf), and the changes from one state to the next (diffSegs).
func TestHostUnion(t *testing.T) {
	a, b := &FDTable{}, &FDTable{}
	end := func(e int64) string {
		if e == offsetMax {
			return "max"
		}
		return fmt.Sprint(e)
	}
	u := unionOf([]rangeLock{
		{owner: a, start: 0, end: 9},
		{owner: b, start: 5, end: 14},
		{owner: b, write: true, start: 15, end: 19},
		{owner: a, write: true, start: 20, end: offsetMax},
		{owner: b, start: 30, end: 39},
	})
	got := ""
	for _, g := range u {
		got += fmt.Sprintf("%d:%d-%s ", g.t, g.start, end(g.end))
	}
	if want := "1:0-14 2:15-max "; got != want {
		t.Errorf("union %q, want %q", got, want)
	}
	if u := unionOf(nil); u != nil {
		t.Errorf("union of nothing: %v", u)
	}
	got = ""
	for _, op := range diffSegs(u, []hostSeg{{0, 4, 1}, {10, 19, 2}}) {
		got += fmt.Sprintf("%d-%s:%d>%d ", op.start, end(op.end), op.from, op.to)
	}
	if want := "5-9:1>0 10-14:1>2 20-max:2>0 "; got != want {
		t.Errorf("diff %q, want %q", got, want)
	}
}
