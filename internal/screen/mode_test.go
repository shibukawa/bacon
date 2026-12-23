package screen

import "testing"

func TestParseMode(t *testing.T) {
	for _, c := range []struct {
		in   string
		want Mode
		bad  bool
	}{
		{in: "720x1600", want: Mode{Width: 720, Height: 1600, DPI: 420, Refresh: 60}},
		{in: "720x1600@320", want: Mode{Width: 720, Height: 1600, DPI: 320, Refresh: 60}},
		{in: "1080", bad: true},
		{in: "720x", bad: true},
		{in: "721x1600", bad: true},
		{in: "100x200", bad: true},
		{in: "720x1600@10", bad: true},
		{in: "720x1600@x", bad: true},
	} {
		got, err := ParseMode(c.in, DefaultMode)
		if c.bad {
			if err == nil {
				t.Errorf("%q: %+v, want an error", c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q: %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
}
