package main

import (
	"slices"
	"testing"
	"time"
)

func TestKeeper(t *testing.T) {
	type end struct {
		code int
		ran  time.Duration
		down bool
	}
	for name, tc := range map[string]struct {
		ends   []end
		other  bool
		code   int
		pauses []time.Duration
	}{
		"stopped":         {ends: []end{{0, time.Hour, false}}},
		"cannot start":    {ends: []end{{1, time.Second, true}}, code: 1},
		"crash, stop":     {ends: []end{{2, 0, false}, {0, time.Hour, false}}, pauses: []time.Duration{time.Second}},
		"another took it": {ends: []end{{2, time.Hour, false}}, other: true, pauses: []time.Duration{time.Second}},
		"crashes early": {ends: []end{{2, time.Hour, false}, {1, 0, true}, {1, 0, true}, {1, time.Minute, false}, {0, 0, false}},
			pauses: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, time.Second}},
	} {
		var pauses []time.Duration
		k := keeper{
			run: func() (int, time.Duration, bool) {
				e := tc.ends[0]
				tc.ends = tc.ends[1:]
				return e.code, e.ran, !e.down
			},
			other: func() bool { return tc.other },
			pause: func(d time.Duration) { pauses = append(pauses, d) },
			log:   func(string) {},
		}
		if code := k.keep(); code != tc.code || !slices.Equal(pauses, tc.pauses) || len(tc.ends) != 0 {
			t.Errorf("%s: exit code %d, pauses %v, runs left %d", name, code, pauses, len(tc.ends))
		}
	}
}
