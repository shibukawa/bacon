package kernel

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/screen"
	"github.com/shibukawa/hwsensor/location"
)

// The HAL's exchange: CMD_GET_LOCATION, then one Fix line of GnssLogger's
// up to four newlines, once the host has given a fix; nothing before.
func TestGNSSFix(t *testing.T) {
	fixes := make(chan location.Fix)
	src := &gnssSource{logf: t.Logf, watch: func(ctx context.Context, f func(location.Fix)) error {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case x := <-fixes:
				f(x)
			}
		}
	}}
	k := &Kernel{gnss: src}
	defer src.stop()
	g := k.openGNSS().(*gnssFile)
	file := NewFile(fileBase{}, nil, O_RDWR|O_NONBLOCK, "")
	buf := make([]byte, 256)

	g.Write(nil, file, []byte("CMD_GET_LOCATION"))
	if _, err := g.Read(nil, file, buf); err != EAGAIN {
		t.Fatalf("before a fix: %v", err)
	}
	if g.Readiness(POLLIN) != 0 {
		t.Fatal("readable before a fix")
	}

	at := time.Date(2026, 12, 26, 3, 4, 5, 0, time.UTC)
	fixes <- location.Fix{Latitude: 35.6812362, Longitude: 139.7671248, Accuracy: 12, Altitude: 40, HasAltitude: true, Time: at}
	for _, ok := src.current(); !ok; _, ok = src.current() {
		time.Sleep(time.Millisecond)
	}
	g.Write(nil, file, []byte("CMD_GET_LOCATION"))
	if g.Readiness(POLLIN) == 0 {
		t.Fatal("not readable after the command")
	}
	var got []byte
	for {
		n, err := g.Read(nil, file, buf[:100]) // the HAL reads 256 at a time; less here
		if err != nil {
			break
		}
		got = append(got, buf[:n]...)
	}
	s := string(got)
	line, ok := strings.CutSuffix(s, "\n\n\n\n")
	if !ok || strings.Contains(line, "\n") {
		t.Fatalf("answer %q", s)
	}
	v := strings.Split(line, ",")
	if len(v) < 12 || v[0] != "Fix" {
		t.Fatalf("fields %q", v)
	}
	num := func(i int) float64 {
		x, err := strconv.ParseFloat(v[i], 64)
		if err != nil {
			t.Fatalf("field %d %q: %v", i, v[i], err)
		}
		return x
	}
	if lat, lon := num(2), num(3); lat < 35.68123 || lat > 35.68124 || lon < 139.76712 || lon > 139.76713 {
		t.Errorf("at %v, %v", lat, lon)
	}
	if num(4) != 40 || num(6) != 12 || int64(num(8)) != at.UnixMilli() {
		t.Errorf("altitude, accuracy, time: %q", v)
	}
	for i := 2; i < len(v); i++ {
		num(i) // the HAL's stod throws on what is not a number
	}

	// A command in pieces, as toybox's printf writes it.
	for _, b := range []byte("xCMD_GET_LOCATION") {
		g.Write(nil, file, []byte{b})
	}
	n, err := g.Read(nil, file, buf)
	if err != nil || string(buf[:n]) != s {
		t.Errorf("in pieces: %q, %v", buf[:n], err)
	}
	g.Write(nil, file, []byte("CMD_GET_LOC"))
	if g.Readiness(POLLIN) != 0 {
		t.Error("answered half a command")
	}
}

// A place set by hand (the viewer's map, bacon android location) is the
// HAL's fix in place of the host's, and the host is not asked while it is.
func TestGNSSPlace(t *testing.T) {
	watching := make(chan bool, 8)
	src := &gnssSource{logf: t.Logf, watch: func(ctx context.Context, f func(location.Fix)) error {
		watching <- true
		f(location.Fix{Latitude: 1, Longitude: 2})
		<-ctx.Done()
		watching <- false
		return ctx.Err()
	}}
	src.publish = func(screen.Location) {} // a screen to tell
	defer src.stop()
	src.start()
	if !<-watching {
		t.Fatal("the host is not asked")
	}
	src.setPlace(screen.Location{Lat: 35.681236, Lon: 139.767125, Alt: 3})
	if <-watching {
		t.Fatal("the host is still asked")
	}
	f, ok := src.current()
	if !ok || f.Latitude != 35.681236 || f.Longitude != 139.767125 || f.Altitude != 3 || f.Time.IsZero() {
		t.Errorf("the place: %+v %v", f, ok)
	}
	if l := src.now(); l.Host || !l.Known || l.Lat != 35.681236 {
		t.Errorf("the viewers': %+v", l)
	}
	src.setPlace(screen.Location{Host: true})
	if !<-watching {
		t.Fatal("the host is not asked again")
	}
	if l := src.now(); !l.Host {
		t.Errorf("not the host's: %+v", l)
	}
}
