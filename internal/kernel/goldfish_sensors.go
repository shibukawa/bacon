package kernel

// The Android Emulator's sensors, which the SDK's sensor HAL
// (android.hardware.sensors@2.1-impl.ranchu, under the multihal) asks the
// emulator for: its qemu pipe "qemud:sensors", which the guest opens on the
// host's vsock port 5000. bacon's device stands still, as the emulator's
// does until it is moved, held as its screen is turned (bacon android
// rotate, the viewer): gravity, and the magnetic field with it, turn with
// the screen's rotation, so that apps see how the device is held (the
// Camera app's photos say their orientation). The rest are the readings of a
// quiet room.
//
// The protocol (device/generic/goldfish/sensors, qemud): messages of a
// length in 4 hex digits and its bytes. The HAL says "time:<ns>", asks
// "list-sensors", which is answered with the mask of the sensors there are
// (by their handles in the HAL's list), turns them on ("set:<name>:1") and
// sets their rate ("set-delay:<ms>"). The host sends values,
// "acceleration:x:y:z" and so on, which the HAL keeps and reports at the
// rates that apps ask for; so they are sent when they change. The HAL of
// the SDK's image asks for the list on a connection of its own, which it
// closes, and listens on another, which says "set:" and asks nothing: the
// values go after the list, or after the first "set:".

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// qemuPipePort is the host's vsock port of the emulator's qemu pipes. Each
// connection starts with the pipe's name, "pipe:<name>" and a NUL.
const qemuPipePort = 5000

// setupQemuPipes serves the emulator's pipes that bacon has.
func (k *Kernel) setupQemuPipes() {
	k.ServeVsock(qemuPipePort, k.serveQemuPipe)
}

func (k *Kernel) serveQemuPipe(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	name, err := r.ReadString(0)
	if err != nil {
		return
	}
	name = strings.TrimSuffix(name, "\x00")
	switch name {
	case "pipe:qemud:sensors":
		s := &gfSensors{rotation: k.screenRotation, turned: k.screenTurned}
		s.serve(r, c)
	case "pipe:multidisplay":
		// The emulator's displays besides the first, which the SDK's
		// vendor's MultiDisplayProvider waits on for the emulator to add
		// (it crashes on a pipe that closes, and is started again at
		// once). bacon adds none: the pipe stays open and says nothing.
		io.Copy(io.Discard, r)
	default:
		k.Unsupported("qemu pipe " + name)
	}
}

func (k *Kernel) screenRotation() int {
	if k.Screen == nil {
		return 0
	}
	return k.Screen.Rotation()
}

func (k *Kernel) screenTurned() <-chan struct{} {
	if k.Screen == nil {
		return nil // never
	}
	return k.Screen.RotationChange()
}

// The sensors there are, by their handles in the HAL's list (sensor_list.h).
// No orientation sensor (deprecated), no hinge (not a foldable), no heart
// rate, light colours or wrist tilt.
const (
	gfSensorAccel       = 0
	gfSensorGyro        = 1
	gfSensorMagnetic    = 2
	gfSensorTemperature = 4
	gfSensorProximity   = 5
	gfSensorLight       = 6
	gfSensorPressure    = 7
	gfSensorHumidity    = 8
	gfSensorMagUncal    = 9
	gfSensorGyroUncal   = 10
	gfSensorAccelUncal  = 17

	gfSensorsMask = 1<<gfSensorAccel | 1<<gfSensorGyro | 1<<gfSensorMagnetic | 1<<gfSensorTemperature |
		1<<gfSensorProximity | 1<<gfSensorLight | 1<<gfSensorPressure | 1<<gfSensorHumidity |
		1<<gfSensorMagUncal | 1<<gfSensorGyroUncal | 1<<gfSensorAccelUncal
)

const (
	gravity = 9.80665
	// The earth's field where the emulator is, in µT, as the device
	// stands upright facing north (the emulator's).
	magneticY, magneticZ = 5.9, -48.4
)

type gfSensors struct {
	rotation func() int
	turned   func() <-chan struct{}

	mu sync.Mutex // one message at a time
	w  io.Writer
}

func (s *gfSensors) serve(r *bufio.Reader, w io.Writer) {
	s.w = w
	done := make(chan struct{})
	defer close(done)
	started := false
	for {
		msg, err := qemudRecv(r)
		if err != nil {
			return
		}
		switch {
		case msg == "list-sensors":
			if err := s.send(strconv.Itoa(gfSensorsMask)); err != nil {
				return
			}
		case strings.HasPrefix(msg, "set:"), strings.HasPrefix(msg, "set-delay:"):
			// The values do not depend on them.
		default:
			continue // time:, which a connection that asks for the list sends first
		}
		if !started {
			started = true
			go s.report(done)
		}
	}
}

// The device turns as a hand turns it: in gfTurnTime, through the angles
// between, with the gyroscope feeling it.
const (
	gfTurnTime  = 300 * time.Millisecond
	gfTurnSteps = 15
)

// report sends the values, and again whenever the device is turned: the
// turn, then where it stopped.
func (s *gfSensors) report(done <-chan struct{}) {
	angle := 90 * float64(s.rotation()&3) // counterclockwise, in degrees
	for {
		turned := s.turned()
		if !s.sendAll(gfMotion(angle, 0)) {
			return
		}
		select {
		case <-done:
			return
		case <-turned:
		}
		to := 90 * float64(s.rotation()&3)
		d := math.Mod(to-angle+360, 360) // the shorter way; half a turn counterclockwise
		if d > 180 {
			d -= 360
		}
		spin := d * math.Pi / 180 / gfTurnTime.Seconds() // rad/s about z, counterclockwise
		tick := time.NewTicker(gfTurnTime / gfTurnSteps)
		for i := 1; i < gfTurnSteps && d != 0; i++ {
			select {
			case <-done:
				tick.Stop()
				return
			case <-tick.C:
			}
			if !s.sendAll(gfMotion(angle+d*float64(i)/gfTurnSteps, spin)) {
				tick.Stop()
				return
			}
		}
		tick.Stop()
		angle = to
	}
}

func (s *gfSensors) sendAll(msgs []string) bool {
	for _, m := range msgs {
		if s.send(m) != nil {
			return false
		}
	}
	return true
}

func (s *gfSensors) send(msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := fmt.Fprintf(s.w, "%04x%s", len(msg), msg)
	return err
}

// gfSensorValues are the messages of the sensors' values for a device that
// stands turned rotation quarters counterclockwise (Android's ROTATION_90 is
// 1).
func gfSensorValues(rotation int) []string { return gfMotion(90*float64(rotation&3), 0) }

// gfMotion are the sensors' values for a device turned angle degrees
// counterclockwise, turning at spin rad/s. Its axes are the screen's in its
// natural (portrait) orientation, x to the right, y up, z out of the
// screen: upright, gravity is felt along +y; turned a quarter
// counterclockwise, along +x; turning counterclockwise, the gyroscope's z
// is positive.
func gfMotion(angle, spin float64) []string {
	sin, cos := math.Sincos(angle * math.Pi / 180)
	clean := func(f float64) float64 { return math.Round(f*1e5)/1e5 + 0 } // no 1e-17, no -0
	ax, ay := clean(gravity*sin), clean(gravity*cos)
	mx, my := clean(magneticY*sin), clean(magneticY*cos)
	spin = clean(spin)
	v := func(name string, x, y, z float64) string {
		return fmt.Sprintf("%s:%g:%g:%g", name, x, y, z)
	}
	return []string{
		v("acceleration", ax, ay, 0),
		v("acceleration-uncalibrated", ax, ay, 0),
		v("gyroscope", 0, 0, spin),
		v("gyroscope-uncalibrated", 0, 0, spin),
		v("magnetic", mx, my, magneticZ),
		v("magnetic-uncalibrated", mx, my, magneticZ),
		"temperature:25",
		"proximity:1", // far: the HAL's range is 1
		"light:400",
		"pressure:1013.25",
		"humidity:40",
		"sync:0",
	}
}

// qemudRecv reads a message of qemud's: its length in 4 hex digits, then
// its bytes.
func qemudRecv(r io.Reader) (string, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(h[:]), 16, 16)
	if err != nil {
		return "", err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}
