// Package screen is between the display of a container (the KMS device of
// internal/kernel) and the viewers that show it (bacon android view).
//
// Scanout buffers are host memory that the guest maps and a viewer shows
// without copies between processes: on macOS IOSurfaces, on Linux memfds. A Server is one screen. The kernel
// shows a frame (a buffer, its format and size); each viewer puts it on its
// window and says so; then the kernel completes the page flip. Viewers send
// input back. A screen has no viewer to wait for when nobody looks at it.
//
// Viewers find a screen by name, in the bootstrap namespace of the login on
// macOS: the protocol runs over Mach messages, which carry the IOSurfaces.
// On Windows it runs over a named pipe of that name, and buffers are
// sections whose handles the screen duplicates into the viewer's process.
// On Linux the name is that of a Unix socket of the abstract namespace,
// which carries the memfds (unix_linux.go). Other systems have no viewer
// yet.
package screen

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// Mode is what the screen is: its size in pixels, its density and how often
// it refreshes.
type Mode struct {
	Width, Height int
	DPI           int
	Refresh       int // Hz
}

// DefaultMode is a phone's screen.
var DefaultMode = Mode{Width: 1080, Height: 2400, DPI: 420, Refresh: 60}

// ParseMode reads a screen's size as WIDTHxHEIGHT, with @DPI after it if
// the density changes too (the label bacon.screen: 720x1600@320). What it
// leaves out is base's.
func ParseMode(s string, base Mode) (Mode, error) {
	m := base
	size, dpi, hasDPI := strings.Cut(s, "@")
	w, h, ok := strings.Cut(size, "x")
	var err error
	if m.Width, err = strconv.Atoi(w); !ok || err != nil {
		return base, fmt.Errorf("screen %q: not WIDTHxHEIGHT[@DPI]", s)
	}
	if m.Height, err = strconv.Atoi(h); err != nil {
		return base, fmt.Errorf("screen %q: not WIDTHxHEIGHT[@DPI]", s)
	}
	if hasDPI {
		if m.DPI, err = strconv.Atoi(dpi); err != nil || m.DPI < 72 || m.DPI > 1000 {
			return base, fmt.Errorf("screen %q: the density is from 72 to 1000 dpi", s)
		}
	}
	if m.Width < 240 || m.Height < 240 || m.Width > 8192 || m.Height > 8192 || m.Width%2 != 0 || m.Height%2 != 0 {
		return base, fmt.Errorf("screen %q: width and height are even, from 240 to 8192", s)
	}
	return m, nil
}

// Pixel formats (DRM fourccs) that viewers show.
const (
	XRGB8888 = 0x34325258 // XR24: B, G, R, X in memory
	ARGB8888 = 0x34325241 // AR24
	XBGR8888 = 0x34324258 // XB24: R, G, B, X in memory (Android's RGBX_8888)
	ABGR8888 = 0x34324241 // AB24 (Android's RGBA_8888)
)

// Frame is what is shown: a buffer, or nothing (Buffer nil: black).
type Frame struct {
	Buffer        *Buffer
	Format        uint32
	Width, Height uint32
	Pitch, Offset uint32
}

// Input events from viewers.
const (
	TouchDown = iota + 1
	TouchMove
	TouchUp
	KeyDown
	KeyUp
)

// Event is input: a touch at X, Y in pixels of the screen, of the finger
// Slot (0 to 9: a pinch has two), or a key (Code is Linux's, such as
// KEY_A).
type Event struct {
	Kind uint8
	Slot uint8
	Code uint16
	X, Y int32
}

// Fingers is how many touches there may be at once.
const Fingers = 10

const eventSize = 12

func putEvents(evs []Event) []byte {
	b := make([]byte, eventSize*len(evs))
	for i, e := range evs {
		p := b[eventSize*i:]
		p[0], p[1] = e.Kind, e.Slot
		le.PutUint16(p[2:], e.Code)
		le.PutUint32(p[4:], uint32(e.X))
		le.PutUint32(p[8:], uint32(e.Y))
	}
	return b
}

func getEvents(b []byte) []Event {
	evs := make([]Event, 0, len(b)/eventSize)
	for len(b) >= eventSize {
		evs = append(evs, Event{Kind: b[0], Slot: b[1], Code: le.Uint16(b[2:]), X: int32(le.Uint32(b[4:])), Y: int32(le.Uint32(b[8:]))})
		b = b[eventSize:]
	}
	return evs
}

var le = binary.LittleEndian

// Message IDs.
const (
	// viewer -> screen
	msgHello  = 1 // Reply: the viewer's port. Data: version.
	msgShown  = 2 // Data: u64 sequence number of the frame now on the window
	msgInput  = 3 // Data: events
	msgBye    = 4 // also screen -> viewer: the screen goes
	msgRotate = 5 // Data: u32 rotation that the viewer asks for (also screen -> viewer: it is now)
	// Data: a Location that the viewer asks for (Host: the host's; also
	// screen -> viewer: where the device is now).
	msgLocation = 6
	// Data: a message of the input method (ime.go): to the device's (viewer
	// -> screen), or from it (screen -> viewer).
	msgIME = 7

	// screen -> viewer
	msgMode   = 10 // Data: width, height, DPI, refresh, rotation. Ports: where the viewer sends to.
	msgBuffer = 11 // Data: id, width, height, pitch. Ports: the buffer (IOSurface).
	msgShow   = 12 // Data: u64 seq, id (0: none), format, width, height, pitch, offset
	msgFree   = 13 // Data: id, which the viewer forgets
)

const protocolVersion = 1

// Options of a viewer (View).
type Options struct {
	// OnRotate is called when the user turns the device in the viewer,
	// with its new rotation, as the screen is told: for the guest to draw
	// for it (Android's user_rotation).
	OnRotate func(rotation int)
	// OnShutdown ends the device at once, after the user said so (the
	// viewer's Shut Down): the screen then goes, and the viewer with it.
	OnShutdown func()
	// OnClose is called when the user closes the viewer (its window, or
	// Quit), before View ends: not when the screen goes. Where View does
	// not return (macOS exits), it is the last thing the viewer does; the
	// caller may call it again after View returns, so it must run once.
	OnClose func()
	// Log gets what the viewer does with the input methods and the
	// clipboards, a line each: what happens, not what is typed or copied
	// (BACON_TRACE_IME adds that, and prints it). Optional.
	Log io.Writer
}

// Hardware keys of the device that viewers press, as Linux's codes.
const (
	KeyVolumeDown = 114
	KeyVolumeUp   = 115
	KeyPower      = 116
	KeyBack       = 158
	KeyForward    = 159
	KeyHome       = 172 // KEY_HOMEPAGE
	KeyAppSelect  = 580 // recent apps
)

// ErrNoScreen: nothing has the screen of that name.
var ErrNoScreen = errors.New("screen: no such screen")

// ErrUnsupported: this system has no viewers (yet).
var ErrUnsupported = errors.New("screen: no viewers on this system")

// ackTimeout is how long a frame waits for a viewer that does not say it
// showed it: the guest is not held up by a viewer that hangs.
const ackTimeout = 100 * time.Millisecond

// Rotations of the device, as Android's Surface.ROTATION_*: the number of
// quarter turns counterclockwise from its natural orientation (portrait).
// The screen stays as it is (its buffers have its mode's size); viewers
// show it turned, and the guest draws for it.
const (
	Rotation0   = 0
	Rotation90  = 1 // turned left: landscape
	Rotation180 = 2
	Rotation270 = 3 // turned right
)

// Server is a screen.
type Server struct {
	Mode Mode
	// OnInput gets the viewers' input. Set before Listen.
	OnInput func(Event)
	// OnRotate sees each rotation that a viewer asks for, after the viewers
	// were told. Set before Listen.
	OnRotate func(rotation int)
	// OnShow sees each frame as it is shown (for tests).
	OnShow func(*Frame)
	// OnLocation sees each location that a viewer asks for: a place, or
	// Host to follow the host's. Whoever owns the location says where the
	// device is then (SetLocation). Set before Listen.
	OnLocation func(Location)
	// Devices says what the device has of the host's (the GPU, sound,
	// cameras...), a line each, for the viewers to print (Client.Devices).
	// Set before Listen.
	Devices func() []string
	// OnIME gets the viewers' messages to the input method in the device
	// (ime.go). Set before Listen.
	OnIME func([]byte)

	mu      sync.Mutex
	viewers []*viewer
	cur     *Frame
	seq     uint64
	waits   []*frameWait
	closed  bool
	stop    func()
	rot     int
	rotCh   chan struct{} // closed when rot changes, see RotationChange
	loc     Location

	imeFocus, imeCursor []byte // the input method's last, for viewers that come later
}

// Rotation is how the device is turned (Rotation0...).
func (s *Server) Rotation() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rot
}

// RotationChange is closed when the device is turned next.
func (s *Server) RotationChange() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rotCh == nil {
		s.rotCh = make(chan struct{})
	}
	return s.rotCh
}

// modeData is the mode message: the mode, the rotation and the location
// (after the 20 bytes of the first viewers), then the devices' lines.
func (s *Server) modeData() []byte {
	b := append(putMode(s.Mode), le.AppendUint32(nil, uint32(s.Rotation()))...)
	b = putLocation(b, s.Location())
	if s.Devices != nil {
		b = append(b, strings.Join(s.Devices(), "\n")...)
	}
	return b
}

// helloData is what a viewer reads in the mode message after the mode.
func helloData(c *Client, data []byte) {
	if len(data) >= 20 {
		c.Rotation = int(le.Uint32(data[16:])) & 3
	}
	if l, ok := getLocation(data[min(len(data), 20):]); ok {
		c.Location = l
	}
	if d := data[min(len(data), 20+locationSize):]; len(d) > 0 {
		c.Devices = strings.Split(string(d), "\n")
	}
}

type frameWait struct {
	seq     uint64
	pending map[*viewer]bool
	done    chan struct{}
	timer   *time.Timer
}

// viewer is a viewer's connection, kept by a transport.
type viewer struct {
	s      *Server
	known  map[*Buffer]bool // buffers it has
	shown  uint64
	send   func(id int32, data []byte, buf *Buffer) error
	closed bool
}

// NewServer makes a screen with nobody looking at it.
func NewServer(m Mode) *Server { return &Server{Mode: m} }

// Show puts f on the screen (nil: black). The channel is closed when every
// viewer has it on its window, or has had ackTimeout for it.
func (s *Server) Show(f *Frame) <-chan struct{} {
	if f != nil && f.Buffer != nil {
		f.Buffer.publish()
	}
	if s.OnShow != nil {
		s.OnShow(f)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	prev := s.cur
	s.cur = f
	w := &frameWait{seq: s.seq, pending: map[*viewer]bool{}, done: make(chan struct{})}
	for _, v := range s.viewers {
		if v.showLocked(s.seq, f) == nil {
			w.pending[v] = true
		}
	}
	if len(w.pending) == 0 {
		close(w.done)
		return w.done
	}
	s.waits = append(s.waits, w)
	w.timer = time.AfterFunc(ackTimeout, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.finishLocked(w)
	})
	if prev == nil || prev.Buffer == nil || f != nil && f.Buffer == prev.Buffer {
		return w.done
	}
	// The flip completes, and the guest draws into the frame before, once
	// the window server no longer shows that: a viewer has the new frame on
	// its window before the screen does, and the guest drawing into what
	// is still on the screen flickers.
	out := make(chan struct{})
	go func() {
		<-w.done
		for end := time.Now().Add(releaseWait); prev.Buffer.inUse() && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		close(out)
	}()
	return out
}

// releaseWait is how long a flip waits for the frame before to leave the
// display: a refresh or two.
const releaseWait = 25 * time.Millisecond

func (s *Server) finishLocked(w *frameWait) {
	for i, x := range s.waits {
		if x == w {
			s.waits = append(s.waits[:i], s.waits[i+1:]...)
			close(w.done)
			if w.timer != nil {
				w.timer.Stop()
			}
			return
		}
	}
}

// Forget tells the viewers that b goes: they drop it.
func (s *Server) Forget(b *Buffer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil && s.cur.Buffer == b {
		s.cur = nil
	}
	for _, v := range s.viewers {
		if v.known[b] {
			delete(v.known, b)
			var d [4]byte
			le.PutUint32(d[:], b.id)
			v.sendLocked(msgFree, d[:], nil)
		}
	}
}

// Viewers is the number of viewers connected.
func (s *Server) Viewers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.viewers)
}

// Close disconnects the viewers and stops listening.
func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	vs := s.viewers
	s.viewers = nil
	for _, w := range append([]*frameWait(nil), s.waits...) {
		s.finishLocked(w)
	}
	stop := s.stop
	// While locked: a viewer's transport closes its connection once the
	// viewer is removed, which it then is.
	for _, v := range vs {
		v.sendLocked(msgBye, nil, nil)
		v.closed = true
	}
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// addViewer starts showing to a new viewer: the mode, then what is on the
// screen. The transport sent the mode already.
func (s *Server) addViewer(v *viewer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	v.s, v.known = s, map[*Buffer]bool{}
	s.viewers = append(s.viewers, v)
	v.shown = s.seq
	if s.cur != nil {
		v.showLocked(s.seq, s.cur)
	}
	s.imeStateLocked(v)
	return true
}

func (s *Server) removeViewer(v *viewer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v.closed = true
	for i, x := range s.viewers {
		if x == v {
			s.viewers = append(s.viewers[:i], s.viewers[i+1:]...)
		}
	}
	for _, w := range append([]*frameWait(nil), s.waits...) {
		delete(w.pending, v)
		if len(w.pending) == 0 {
			s.finishLocked(w)
		}
	}
}

// received handles a message from a viewer.
func (s *Server) received(v *viewer, id int32, data []byte) {
	switch id {
	case msgShown:
		if len(data) < 8 {
			return
		}
		seq := le.Uint64(data)
		s.mu.Lock()
		v.shown = max(v.shown, seq)
		for _, w := range append([]*frameWait(nil), s.waits...) {
			if w.seq <= seq && w.pending[v] {
				delete(w.pending, v)
				if len(w.pending) == 0 {
					s.finishLocked(w)
				}
			}
		}
		s.mu.Unlock()
	case msgInput:
		if f := s.OnInput; f != nil {
			for _, e := range getEvents(data) {
				f(e)
			}
		}
	case msgRotate:
		if len(data) < 4 {
			return
		}
		r := int(le.Uint32(data)) & 3
		s.mu.Lock()
		s.rot = r
		if s.rotCh != nil {
			close(s.rotCh)
			s.rotCh = nil
		}
		for _, x := range s.viewers {
			x.sendLocked(msgRotate, le.AppendUint32(nil, uint32(r)), nil)
		}
		s.mu.Unlock()
		if f := s.OnRotate; f != nil {
			f(r)
		}
	case msgIME:
		if s.OnIME != nil && len(data) > 0 {
			s.OnIME(append([]byte(nil), data...))
		}
	case msgLocation:
		if l, ok := getLocation(data); ok && s.OnLocation != nil {
			s.OnLocation(l)
		}
	case msgBye:
		s.removeViewer(v)
	}
}

func (v *viewer) sendLocked(id int32, data []byte, b *Buffer) error {
	if v.closed {
		return errors.New("screen: viewer gone")
	}
	err := v.send(id, data, b)
	if err != nil {
		v.closed = true
	}
	return err
}

// showLocked sends the frame, and its buffer first if the viewer does not
// have it yet.
func (v *viewer) showLocked(seq uint64, f *Frame) error {
	var id uint32
	if f != nil && f.Buffer != nil {
		b := f.Buffer
		id = b.id
		if !v.known[b] {
			var d [16]byte
			le.PutUint32(d[0:], b.id)
			le.PutUint32(d[4:], b.Width)
			le.PutUint32(d[8:], b.Height)
			le.PutUint32(d[12:], b.Pitch)
			if err := v.sendLocked(msgBuffer, d[:], b); err != nil {
				return err
			}
			v.known[b] = true
		}
	}
	var d [32]byte
	le.PutUint64(d[0:], seq)
	le.PutUint32(d[8:], id)
	if f != nil {
		le.PutUint32(d[12:], f.Format)
		le.PutUint32(d[16:], f.Width)
		le.PutUint32(d[20:], f.Height)
		le.PutUint32(d[24:], f.Pitch)
		le.PutUint32(d[28:], f.Offset)
	}
	return v.sendLocked(msgShow, d[:], nil)
}

func putMode(m Mode) []byte {
	var d [16]byte
	le.PutUint32(d[0:], uint32(m.Width))
	le.PutUint32(d[4:], uint32(m.Height))
	le.PutUint32(d[8:], uint32(m.DPI))
	le.PutUint32(d[12:], uint32(m.Refresh))
	return d[:]
}

func getMode(d []byte) (Mode, bool) {
	if len(d) < 16 {
		return Mode{}, false
	}
	return Mode{Width: int(le.Uint32(d)), Height: int(le.Uint32(d[4:])), DPI: int(le.Uint32(d[8:])), Refresh: int(le.Uint32(d[12:]))}, true
}

// What a viewer receives (Client.Next).
type (
	// Added is a buffer that frames will show. Surface is the
	// system's handle (an IOSurfaceRef on macOS), the client's to release
	// (Client.Release) once Forget names it.
	Added struct {
		ID                   uint32
		Width, Height, Pitch uint32
		Surface              uintptr
		GPU                  *GPUMemory // Windows: the buffer is the GPU's memory (Surface is 0)
	}
	// Show is a frame to put on the window, then to confirm with Shown.
	Show struct {
		Seq                          uint64
		ID                           uint32 // 0: nothing, black
		Format                       uint32
		Width, Height, Pitch, Offset uint32
	}
	// Forget says that a buffer goes.
	Forget struct{ ID uint32 }
	// Rotated says how the device is turned now (Rotation0...).
	Rotated struct{ Rotation int }
	// Closed says that the screen went (the container stopped).
	Closed struct{}
)

func getShow(d []byte) (Show, bool) {
	if len(d) < 32 {
		return Show{}, false
	}
	return Show{Seq: le.Uint64(d), ID: le.Uint32(d[8:]), Format: le.Uint32(d[12:]), Width: le.Uint32(d[16:]),
		Height: le.Uint32(d[20:]), Pitch: le.Uint32(d[24:]), Offset: le.Uint32(d[28:])}, true
}

// GPUMemory is a buffer of the screen in the memory of the host's GPU, as a
// viewer on Windows gets it: an NT handle of the viewer's, which it closes,
// to Vulkan memory (VK_EXTERNAL_MEMORY_HANDLE_TYPE_OPAQUE_WIN32_BIT) of
// MemoryType and Size on the GPU of DeviceUUID.
type GPUMemory struct {
	Handle     uintptr
	MemoryType uint32
	Size       uint64
	DeviceUUID [16]byte
}

// Buffer is scanout memory: Size bytes at Host in this process, which
// viewers can show.
type Buffer struct {
	Host                 uintptr
	Size                 uint64
	Width, Height, Pitch uint32
	// File is what Host maps, from its start, if the memory is a file
	// (a memfd on Linux, which stub processes map too); else nil.
	File *os.File

	id     uint32
	surf   uintptr // IOSurfaceRef
	mem    []byte  // the mapping of File
	port   uint32  // its Mach port, for viewers
	shadow uintptr // macOS, NewShmBuffer: the IOSurface's memory, a copy of Host's

	section uintptr    // Windows: the section that Host is a view of
	gpu     *gpuMemory // Windows, NewGPUBuffer: the Vulkan memory that Host maps
}

var nextBuffer struct {
	sync.Mutex
	id uint32
}

func bufferID() uint32 {
	nextBuffer.Lock()
	defer nextBuffer.Unlock()
	nextBuffer.id++
	return nextBuffer.id
}

func uintptrOf(b []byte) uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(b))) }

// ptrOf is memory at a, which is not Go's.
func ptrOf(a uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&a)) }

// ServiceName is the name under which a container's screen is found.
func ServiceName(containerID string) string {
	if len(containerID) > 12 {
		containerID = containerID[:12]
	}
	return "com.github.shibukawa.bacon.screen." + containerID
}
