package kernel

// The host's location for Android (hwsensor), as Cuttlefish's GNSS HAL
// (android.hardware.gnss-service.example, AOSP's gnss/aidl/default) reads
// it: Cuttlefish's init links /dev/gnss1 to /dev/hvc7, a virtio console of
// its host. Once a second the HAL opens the device (O_NONBLOCK), writes
// CMD_GET_LOCATION, waits 20 ms for EPOLLIN, and reads what is there up to
// a mark of four newlines: a line as GnssLogger writes them,
//
//	Fix,Provider,LatitudeDegrees,LongitudeDegrees,AltitudeMeters,SpeedMps,
//	AccuracyMeters,BearingDegrees,UnixTimeMillis,SpeedAccuracyMps,
//	BearingAccuracyDegrees,elapsedRealtimeNanos
//
// (FixLocationParser). It keeps the last such answer, and without one (no
// device, nothing read yet) it reports its made-up place in Mountain View.
// The host is asked from the first open on, so that a container whose apps
// never want the location asks the host nothing: through bacon serve
// (HostLocation, package container's location.go), as a container's own
// process may not ask Windows.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
	"github.com/shibukawa/hwsensor/location"
)

const (
	hvcMajor  = 229 // the hvc consoles
	gnssMinor = 7   // /dev/hvc7, Cuttlefish's /dev/gnss1

	gnssRetry = 30 * time.Second // after the host's service said no
)

// gnssSource is the host's location as hwsensor last told it.
type gnssSource struct {
	watch func(context.Context, func(location.Fix)) error // location.Watch; tests change it
	logf  func(string, ...any)

	mu      sync.Mutex
	fix     location.Fix
	has     bool
	started bool
	cancel  context.CancelFunc
}

func (k *Kernel) setupGNSS(dev *vfs.Inode) {
	n := vfs.NewInode(dev.FS, S_IFCHR|0o666) // the HAL runs as nobody
	n.Rdev = vfs.Mkdev(hvcMajor, gnssMinor)
	dev.SetChild("hvc7", n)
	if k.gnss == nil {
		watch := k.HostLocation
		if watch == nil {
			watch = func(ctx context.Context, f func(location.Fix)) error { return location.Watch(ctx, f) }
		}
		k.gnss = &gnssSource{watch: watch, logf: func(format string, args ...any) {
			msg := fmt.Sprintf(format, args...)
			k.Unsupported(msg)
			fmt.Fprintf(os.Stderr, "bacon: %s\n", msg)
		}}
	}
}

// start asks the host from now on, until stop.
func (s *gnssSource) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return
	}
	s.started = true
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go func() {
		last := ""
		for ctx.Err() == nil {
			err := s.watch(ctx, func(f location.Fix) {
				s.mu.Lock()
				s.fix, s.has = f, true
				s.mu.Unlock()
			})
			if ctx.Err() != nil {
				return
			}
			if err != nil && err.Error() != last {
				last = err.Error() // once, not every retry
				s.logf("%v", err)  // hwsensor's errors say "location:"
			}
			select {
			case <-ctx.Done():
			case <-time.After(gnssRetry):
			}
		}
	}()
}

func (s *gnssSource) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

// current is the last fix, if there is one.
func (s *gnssSource) current() (location.Fix, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fix, s.has
}

// gnssLine is the HAL's answer for f, with its end mark.
func gnssLine(f location.Fix) string {
	alt := 0.0
	if f.HasAltitude {
		alt = f.Altitude
	}
	speed, course := 0.0, 0.0
	if f.HasSpeed {
		speed = f.Speed
	}
	if f.HasCourse {
		course = f.Course
	}
	acc := f.Accuracy
	if acc <= 0 {
		acc = 50 // not known: a city block, not a point
	}
	ms := f.Time.UnixMilli()
	if f.Time.IsZero() {
		ms = time.Now().UnixMilli()
	}
	return fmt.Sprintf("Fix,GPS,%.7f,%.7f,%.1f,%.2f,%.1f,%.1f,%d,0,0,0\n\n\n\n",
		f.Latitude, f.Longitude, alt, speed, acc, course, ms)
}

// gnssFile is an open of /dev/hvc7.
type gnssFile struct {
	fileBase
	src *gnssSource

	mu  sync.Mutex
	cmd []byte // written, not yet a whole command
	out []byte // to be read
	q   WaitQueue
}

func (k *Kernel) openGNSS() FileOps {
	k.gnss.start()
	return &gnssFile{src: k.gnss}
}

const gnssGetLocation = "CMD_GET_LOCATION"

// Write takes the HAL's commands, in as many writes as they come (the HAL
// writes one at once; toybox's printf a byte at a time): CMD_GET_LOCATION has
// the last fix read back, and nothing while the host has given none.
func (g *gnssFile) Write(t *Thread, _ *File, p []byte) (int, error) {
	g.mu.Lock()
	g.cmd = append(g.cmd, p...)
	asked := 0
	for {
		i := strings.Index(string(g.cmd), gnssGetLocation)
		if i < 0 {
			break
		}
		asked++
		g.cmd = g.cmd[i+len(gnssGetLocation):]
	}
	if keep := len(gnssGetLocation) - 1; len(g.cmd) > keep {
		g.cmd = append(g.cmd[:0], g.cmd[len(g.cmd)-keep:]...) // the start of one, at most
	}
	f, ok := g.src.current()
	if ok && asked > 0 {
		g.out = append(g.out, gnssLine(f)...)
	}
	g.mu.Unlock()
	if ok && asked > 0 {
		g.q.Notify()
	}
	return len(p), nil
}

func (g *gnssFile) Read(t *Thread, file *File, p []byte) (int, error) {
	var ch chan struct{}
	defer func() {
		if ch != nil {
			g.q.Unsubscribe(ch)
		}
	}()
	for {
		g.mu.Lock()
		if len(g.out) > 0 {
			n := copy(p, g.out)
			g.out = g.out[n:]
			g.mu.Unlock()
			return n, nil
		}
		g.mu.Unlock()
		if file.NonBlock() {
			return 0, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			g.q.Subscribe(ch)
			continue
		}
		if err := t.Block(ch, -1); err == EINTR {
			return 0, ERESTARTSYS
		}
	}
}

func (g *gnssFile) Readiness(mask uint32) uint32 {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := mask & POLLOUT
	if len(g.out) > 0 {
		r |= mask & (POLLIN | POLLRDNORM)
	}
	return r
}

func (g *gnssFile) Queue() *WaitQueue { return &g.q }

func (g *gnssFile) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFCHR | 0o666, Rdev: vfs.Mkdev(hvcMajor, gnssMinor), Nlink: 1, Blksize: 4096}, nil
}
