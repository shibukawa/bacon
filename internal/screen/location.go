package screen

import "math"

// Location is where the device is: where the host is (Host), as far as it
// said (Known), or a place that was set (on the viewer's map, bacon android
// location).
type Location struct {
	Host          bool
	Known         bool
	Lat, Lon, Alt float64 // degrees, and meters above the sea
}

// Located says where the device is now (Client.Next).
type Located struct{ Location }

const locationSize = 32 // u32 flags, u32 0, f64 lat, lon, alt

const (
	locHost  = 1
	locKnown = 2
)

func putLocation(b []byte, l Location) []byte {
	var f uint32
	if l.Host {
		f |= locHost
	}
	if l.Known {
		f |= locKnown
	}
	b = le.AppendUint32(b, f)
	b = le.AppendUint32(b, 0)
	for _, v := range []float64{l.Lat, l.Lon, l.Alt} {
		b = le.AppendUint64(b, math.Float64bits(v))
	}
	return b
}

func getLocation(d []byte) (Location, bool) {
	if len(d) < locationSize {
		return Location{}, false
	}
	f := le.Uint32(d)
	g := func(i int) float64 { return math.Float64frombits(le.Uint64(d[8+8*i:])) }
	return Location{Host: f&locHost != 0, Known: f&locKnown != 0, Lat: g(0), Lon: g(1), Alt: g(2)}, true
}

// Location is where the device is.
func (s *Server) Location() Location {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loc
}

// SetLocation says where the device is now: every viewer is told
// (Located), and those that come later when they connect.
func (s *Server) SetLocation(l Location) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loc == l {
		return
	}
	s.loc = l
	d := putLocation(nil, l)
	for _, v := range s.viewers {
		v.sendLocked(msgLocation, d, nil)
	}
}
