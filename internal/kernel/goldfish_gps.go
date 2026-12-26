package kernel

// The Android Emulator's GPS, which the SDK's GNSS HAL
// (android.hardware.gnss-service.ranchu) reads from the emulator: its qemu
// pipe "qemud:gps", on the host's vsock port 5000, where the emulator writes
// NMEA sentences, $GPGGA (the fix and its altitude) and $GPRMC (the place),
// each second. bacon says where the device is: where the host is
// (hwsensor's location: Core Location, GeoClue, Windows's Geolocator), or a
// place that was set (the viewer's map, bacon android location), as
// screen.Location. Until the host has said where
// it is, there is no fix, as a device that has not found its satellites.

import (
	"context"
	"fmt"
	"math"
	"net"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/screen"
	hostloc "github.com/shibukawa/hwsensor/location"
)

// gpsPeriod is how often the fix is sent, as a receiver's.
const gpsPeriod = time.Second

// location is where the device is, and who wants to know.
type location struct {
	mu      sync.Mutex
	want    screen.Location // Host, or the place that was set
	host    screen.Location // the host's last, Known once it said
	changed chan struct{}   // closed when where the device is changes
	readers int             // connections of the GPS
	stop    func()          // ends watching the host
	logf    func(string, ...any)
	publish func(screen.Location) // tells the viewers
}

// hostWatch watches where the host is; tests replace it.
var hostWatch = func(ctx context.Context, f func(lat, lon, alt float64)) error {
	return hostloc.Watch(ctx, func(fx hostloc.Fix) {
		f(fx.Latitude, fx.Longitude, fx.Altitude) // 0 m where it is not known
	}, hostloc.WithAppID("bacon"))
}

func (k *Kernel) loc() *location {
	k.locOnce.Do(func() {
		k.location = &location{
			want:    screen.Location{Host: true},
			changed: make(chan struct{}),
			logf:    func(f string, a ...any) { k.Unsupported(fmt.Sprintf(f, a...)) },
		}
		if k.Screen != nil {
			k.location.publish = k.Screen.SetLocation
			k.Screen.OnLocation = k.location.set
			k.Screen.SetLocation(k.location.now())
		}
	})
	return k.location
}

// now is where the device is.
func (l *location) now() screen.Location {
	if l.want.Host {
		h := l.host
		h.Host = true // also before the host said where it is
		return h
	}
	return l.want
}

// current is where the device is, and a channel closed when that changes.
func (l *location) current() (screen.Location, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.now(), l.changed
}

// set is where the device is to be: a place, or where the host is (Host).
func (l *location) set(want screen.Location) {
	l.mu.Lock()
	if want.Host {
		want = screen.Location{Host: true}
	} else {
		want.Known = true
	}
	l.want = want
	l.watchLocked()
	l.changeLocked()
	l.mu.Unlock()
}

// fromHost is where the host said it is.
func (l *location) fromHost(lat, lon, alt float64) {
	l.mu.Lock()
	l.host = screen.Location{Host: true, Known: true, Lat: lat, Lon: lon, Alt: alt}
	if l.want.Host {
		l.changeLocked()
	}
	l.mu.Unlock()
}

func (l *location) changeLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
	if l.publish != nil {
		now := l.now()
		go l.publish(now)
	}
}

// watchLocked watches the host while the GPS is read and the device is
// where the host is, and only then: macOS shows that its location is used.
func (l *location) watchLocked() {
	on := l.readers > 0 && l.want.Host
	switch {
	case on && l.stop == nil:
		ctx, cancel := context.WithCancel(context.Background())
		l.stop = cancel
		go func() {
			if err := hostWatch(ctx, l.fromHost); err != nil && ctx.Err() == nil {
				l.logf("location: the host's is not known: %v", err)
			}
		}()
	case !on && l.stop != nil:
		l.stop()
		l.stop = nil
	}
}

func (l *location) reading(delta int) {
	l.mu.Lock()
	l.readers += delta
	l.watchLocked()
	l.mu.Unlock()
}

// serveGPS writes the fix to a connection of the GPS each second, and at
// once when the device moves.
func (k *Kernel) serveGPS(c net.Conn) {
	l := k.loc()
	l.reading(1)
	defer l.reading(-1)
	done := make(chan struct{})
	go func() { // the HAL says nothing: this sees it go
		var b [64]byte
		for {
			if _, err := c.Read(b[:]); err != nil {
				close(done)
				return
			}
		}
	}()
	tick := time.NewTicker(gpsPeriod)
	defer tick.Stop()
	for {
		now, changed := l.current()
		if now.Known {
			if _, err := c.Write([]byte(nmeaFix(now, time.Now()))); err != nil {
				return
			}
		}
		select {
		case <-done:
			return
		case <-changed:
		case <-tick.C:
		}
	}
}

// nmeaFix is a fix at l, at t: $GPGGA, then $GPRMC, as the emulator sends
// them (and the HAL parses: GGA's altitude, RMC's place).
func nmeaFix(l screen.Location, t time.Time) string {
	t = t.UTC()
	hms := t.Format("150405")
	lat, ns := nmeaAngle(l.Lat, 2), "N"
	if l.Lat < 0 {
		ns = "S"
	}
	lon, ew := nmeaAngle(l.Lon, 3), "E"
	if l.Lon < 0 {
		ew = "W"
	}
	gga := fmt.Sprintf("GPGGA,%s,%s,%s,%s,%s,1,08,1.0,%.1f,M,0.0,M,,", hms, lat, ns, lon, ew, l.Alt)
	rmc := fmt.Sprintf("GPRMC,%s,A,%s,%s,%s,%s,0.0,0.0,%s,0.0,E", hms, lat, ns, lon, ew, t.Format("020106"))
	return nmeaSentence(gga) + nmeaSentence(rmc)
}

// nmeaAngle is degrees as NMEA has them: whole degrees (in width digits)
// and minutes, to 4 places.
func nmeaAngle(deg float64, width int) string {
	deg = math.Abs(deg)
	d := math.Floor(deg)
	m := (deg - d) * 60
	if math.Round(m*1e4) >= 60e4 { // 59.99996 minutes is the next degree
		d, m = d+1, 0
	}
	return fmt.Sprintf("%0*d%07.4f", width, int(d), m)
}

// nmeaSentence is $body*checksum and CR LF.
func nmeaSentence(body string) string {
	var sum byte
	for i := 0; i < len(body); i++ {
		sum ^= body[i]
	}
	return fmt.Sprintf("$%s*%02X\r\n", body, sum)
}
