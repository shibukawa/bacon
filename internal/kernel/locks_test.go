package kernel

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// TestLockRanges checks how a POSIX owner's locks are split and merged.
func TestLockRanges(t *testing.T) {
	a, b := &FDTable{}, &FDTable{}
	type op struct {
		owner         *FDTable
		write, unlock bool
		start, end    int64
	}
	for _, tc := range []struct {
		ops    []op
		want   string
		weaker bool // of the last op
	}{
		{[]op{{a, true, false, 0, 10}, {a, true, false, 10, 20}}, "a W 0-20", false},
		{[]op{{a, true, false, 0, 10}, {a, true, false, 5, 15}}, "a W 0-15", false},
		{[]op{{a, true, false, 0, 30}, {a, false, true, 10, 20}}, "a W 0-10, a W 20-30", true},
		{[]op{{a, true, false, 0, 30}, {a, false, false, 10, 20}}, "a R 10-20, a W 0-10, a W 20-30", true},
		{[]op{{a, false, false, 0, 30}, {a, true, false, 10, 20}}, "a R 0-10, a R 20-30, a W 10-20", false},
		{[]op{{a, true, false, 0, lockEOF}, {a, false, true, 100, lockEOF}}, "a W 0-100", true},
		{[]op{{a, true, false, 0, 10}, {b, true, false, 10, 20}}, "a W 0-10, b W 10-20", false},
		{[]op{{a, true, false, 0, 10}, {a, false, true, 20, 30}}, "a W 0-10", false},
	} {
		var il inodeLocks
		var weaker bool
		for _, o := range tc.ops {
			weaker = il.apply(fileLock{kind: lkPOSIX, owner: o.owner, write: o.write, start: o.start, end: o.end}, o.unlock)
		}
		var got []string
		for _, l := range il.locks {
			who := map[any]string{a: "a", b: "b"}[l.owner]
			typ := map[bool]string{true: "W", false: "R"}[l.write]
			end := fmt.Sprint(l.end)
			if l.end == lockEOF {
				end = "EOF"
			}
			got = append(got, fmt.Sprintf("%s %s %d-%s", who, typ, l.start, end))
		}
		sort.Strings(got)
		want := strings.Split(tc.want, ", ")
		sort.Strings(want)
		if g, w := strings.Join(got, ", "), strings.Join(want, ", "); g != w || weaker != tc.weaker {
			t.Errorf("%v: got %q (weaker %v), want %q (weaker %v)", tc.ops, g, weaker, w, tc.weaker)
		}
	}
}
