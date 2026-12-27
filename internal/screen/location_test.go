package screen

import "testing"

// TestLocation: a viewer asks for a place, the owner says where the device
// is, every viewer is told, and a viewer that comes later finds it in the
// mode message.
func TestLocation(t *testing.T) {
	s := NewServer(DefaultMode)
	var asked []Location
	s.OnLocation = func(l Location) { asked = append(asked, l) }
	var told []Location
	v := &viewer{send: func(id int32, data []byte, _ *Buffer) error {
		if id == msgLocation {
			l, _ := getLocation(data)
			told = append(told, l)
		}
		return nil
	}}
	s.addViewer(v)
	tokyo := Location{Known: true, Lat: 35.681236, Lon: 139.767125, Alt: 3}
	s.received(v, msgLocation, putLocation(nil, tokyo))
	if len(asked) != 1 || asked[0] != tokyo {
		t.Fatalf("asked %v", asked)
	}
	s.SetLocation(tokyo)
	s.SetLocation(tokyo) // the same: nobody is told again
	if len(told) != 1 || told[0] != tokyo {
		t.Errorf("told %v", told)
	}
	d := s.modeData()
	if l, ok := getLocation(d[20:]); !ok || l != tokyo {
		t.Errorf("mode message: %v %v", l, ok)
	}
	host := Location{Host: true}
	if l, _ := getLocation(putLocation(nil, host)); l != host {
		t.Errorf("host: %v", l)
	}
}

func TestHelloDevices(t *testing.T) {
	s := NewServer(DefaultMode)
	s.Devices = func() []string { return []string{"GPU: the host's", "sound: speaker"} }
	var c Client
	helloData(&c, s.modeData())
	if len(c.Devices) != 2 || c.Devices[1] != "sound: speaker" {
		t.Errorf("devices %q", c.Devices)
	}
	s.Devices = nil
	c = Client{}
	helloData(&c, s.modeData())
	if c.Devices != nil {
		t.Errorf("no devices: %q", c.Devices)
	}
}
