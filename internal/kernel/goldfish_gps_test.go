package kernel

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/screen"
)

func TestNMEAFix(t *testing.T) {
	at := time.Date(2026, 12, 25, 3, 4, 5, 0, time.UTC)
	got := nmeaFix(screen.Location{Known: true, Lat: 35.681236, Lon: 139.767125, Alt: 3}, at)
	want := "$GPGGA,030405,3540.8742,N,13946.0275,E,1,08,1.0,3.0,M,0.0,M,,*" // then the checksum
	if !strings.HasPrefix(got, want) {
		t.Errorf("GGA:\n%s\nwant %s", got, want)
	}
	if !strings.Contains(got, "\r\n$GPRMC,030405,A,3540.8742,N,13946.0275,E,0.0,0.0,251226,0.0,E*") || !strings.HasSuffix(got, "\r\n") {
		t.Errorf("RMC:\n%s", got)
	}
	south := nmeaFix(screen.Location{Known: true, Lat: -33.8568, Lon: -0.5}, at)
	if !strings.Contains(south, ",3351.4080,S,00030.0000,W,") {
		t.Errorf("south and west: %s", south)
	}
	if s := nmeaSentence("GPGGA,123519"); s != "$GPGGA,123519*77\r\n" {
		t.Errorf("checksum: %q", s)
	}
	if a := nmeaAngle(10.9999999, 2); a != "1100.0000" {
		t.Errorf("a minute that rounds up: %s", a)
	}
}

// TestGPS: the device is where the host is until a place is set; the host is
// watched only while the GPS is read and the host's location is wanted.
func TestGPS(t *testing.T) {
	watching := make(chan bool, 4)
	defer func(w func(context.Context, func(lat, lon, alt float64)) error) { hostWatch = w }(hostWatch)
	hostWatch = func(ctx context.Context, f func(lat, lon, alt float64)) error {
		watching <- true
		f(35.681236, 139.767125, 3)
		<-ctx.Done()
		watching <- false
		return nil
	}
	k := &Kernel{Screen: screen.NewServer(screen.DefaultMode)}
	k.loc()
	if l := k.Screen.Location(); !l.Host || l.Known {
		t.Errorf("before the host said: %+v", l)
	}
	guest, host := net.Pipe()
	defer guest.Close()
	go k.serveGPS(host)
	guest.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(guest)
	line := func() string {
		s, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if !<-watching {
		t.Fatal("the host is not watched")
	}
	if l := line(); !strings.Contains(l, ",3540.8742,N,13946.0275,E,") {
		t.Errorf("the host's: %q", l)
	}
	k.Screen.OnLocation(screen.Location{Lat: 51.5007, Lon: -0.1246, Alt: 10}) // a viewer's map
	if <-watching {
		t.Fatal("still watching")
	}
	for {
		l := line()
		if strings.Contains(l, ",5130.0420,N,00007.4760,W,") {
			break
		}
	}
	waitFor(t, "the viewers told of the map's place", func() bool { return k.Screen.Location().Lat == 51.5007 && !k.Screen.Location().Host })
}
