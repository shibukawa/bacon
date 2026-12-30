package container

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/screen"
	"github.com/shibukawa/bacon/internal/virgl"
)

// AddDevice adds a device in the syntax of docker run --device:
// PATH[:CONTAINERPATH][:PERMISSIONS]. There is no Linux host to take devices
// from; the known names stand for devices bacon emulates.
func (s *Spec) AddDevice(dev string) error {
	host, rest, _ := strings.Cut(dev, ":")
	guest, _, _ := strings.Cut(rest, ":")
	if !strings.HasPrefix(guest, "/") { // absent, or permissions
		guest = host
	}
	if path.Clean(guest) != path.Clean(host) {
		return fmt.Errorf("device %s: cannot appear under another path", dev)
	}
	if IsLocationDevice(host) {
		s.Location = true // the host's location, for Android's GNSS HAL (location.go)
		return nil
	}
	switch path.Clean(host) {
	case "/dev/snd", "/dev/snd/pcmC0D0c":
		s.Audio = kernel.AudioAll
	case "/dev/snd/controlC0", "/dev/snd/pcmC0D0p":
		s.Audio = max(s.Audio, kernel.AudioOutput)
	case "/dev/video10", "/dev/video11":
		s.Video = true
	case "/dev/video0", "/dev/video1", "/dev/video2", "/dev/video3", "/dev/video4", "/dev/video5", "/dev/video6", "/dev/video7":
		s.Cameras = true // the host's cameras, as many as it has
	case "/dev/dri/card0", "/dev/input", "/dev/input/event0", "/dev/input/event1":
		if s.Screen == nil { // the screen comes with its input, and the reverse
			m := screen.DefaultMode
			s.Screen = &m
		}
	case "/dev/binder", "/dev/hwbinder", "/dev/vndbinder":
		s.Android = true // binder comes with the rest of what Android needs
	default:
		return fmt.Errorf("device %s: not available in bacon", host)
	}
	return nil
}

// Labels that keep a device out of an Android container, with "off" as their
// value (AndroidDevices). bacon.screen is also the screen's size (SetScreen).
const (
	LabelScreen   = "bacon.screen"
	LabelSound    = "bacon.sound"
	LabelCamera   = "bacon.camera"
	LabelLocation = "bacon.location"
	LabelTimeZone = "bacon.timezone" // Android's time zone, instead of the host's
)

// LabelOff reports whether the value of a label turns its device off.
func LabelOff(v string) bool {
	switch strings.ToLower(v) {
	case "off", "false", "0", "no", "none":
		return true
	}
	return false
}

// AndroidDevices gives an Android container (--device /dev/binder) what a
// phone has without more --device: the screen with its input, sound and the
// microphone, the host's cameras and its location, and adbd the host adb's
// key. The labels above, set to
// off, leave one out; a --device of it brings it all the same.
func (s *Spec) AndroidDevices(labels map[string]string) {
	if !s.Android {
		return
	}
	if s.Screen == nil && !LabelOff(labels[LabelScreen]) {
		m := screen.DefaultMode
		s.Screen = &m
	}
	if s.Audio == kernel.AudioNone && !LabelOff(labels[LabelSound]) {
		s.Audio = kernel.AudioAll
	}
	s.Cameras = s.Cameras || !LabelOff(labels[LabelCamera])
	s.Location = s.Location || !LabelOff(labels[LabelLocation])
	s.ADBKeys = HostADBKeys()
	s.TimeZone = labels[LabelTimeZone]
	if s.TimeZone == "" {
		s.TimeZone = HostTimeZone()
	}
}

// SetScreen sets the size of the screen that /dev/dri/card0 brings, from
// the label bacon.screen (screen.ParseMode); an empty v keeps the phone's.
func (s *Spec) SetScreen(v string) error {
	if v == "" || LabelOff(v) || s.Screen == nil {
		return nil
	}
	m, err := screen.ParseMode(v, *s.Screen)
	if err != nil {
		return err
	}
	*s.Screen = m
	return nil
}

// IsAndroid tells an image that bacon android pull made: by its label, or,
// for those made before it had one, by Android's environment.
func IsAndroid(labels map[string]string, env []string) bool {
	if _, ok := labels["io.github.shibukawa.bacon.android"]; ok { // androidimg.Label
		return true
	}
	for _, e := range env {
		if e == "ANDROID_ROOT=/system" {
			return true
		}
	}
	return false
}

// AndroidImage gives a container of an Android image (IsAndroid) binder
// and root's privileges, which Android's init needs, without options; with
// binder, AndroidDevices gives it the rest of a phone.
func (s *Spec) AndroidImage() error {
	if err := s.AddDevice("/dev/binder"); err != nil {
		return err
	}
	caps, err := kernel.ContainerCaps(true, nil, nil)
	if err != nil {
		return err
	}
	s.Caps, s.Privileged = &caps, true
	return nil
}

// serveDocker makes the sockets of the Docker Engine API. As in Docker Desktop
// they belong to root, and only its group may connect as well.
func (c *Container) serveDocker() error {
	if c.Spec.Docker == nil {
		return nil
	}
	for _, p := range c.Spec.DockerSockets {
		if _, err := c.MkdirAll(path.Dir(p)); err != nil {
			return fmt.Errorf("docker socket %s: %w", p, err)
		}
		if err := c.K.ServeUnix(p, 0o660, c.Spec.Docker); err != nil {
			return fmt.Errorf("docker socket %s: %w", p, err)
		}
	}
	return nil
}

// setupAudio starts the PulseAudio server if the container has sound.
func (c *Container) setupAudio() error {
	if c.Spec.Audio == kernel.AudioNone {
		return nil
	}
	if _, err := c.MkdirAll(path.Dir(kernel.PulseSocket)); err != nil {
		return err
	}
	return c.K.ServePulse()
}

// AndroidGPU gives an Android container with a screen the host's GPU, as
// --gpus all does, where bacon can: ANGLE, so SurfaceFlinger and the apps,
// then draw with Venus on the host's Vulkan instead of SwiftShader on the
// CPU. The label bacon.gpu=off (label is its value) keeps SwiftShader. Where
// bacon cannot, it says why (also in NoGPU): the container then draws on the
// CPU. It is asked at each start, as the host may have changed.
func (s *Spec) AndroidGPU(label string) error {
	if s.GPU || !s.Android || s.Screen == nil {
		return nil
	}
	if LabelOff(label) {
		s.NoGPU = "the label bacon.gpu=off"
		return nil
	}
	err := virgl.ScreensGPU()
	if err == nil && !kernel.GPUSupported {
		err = errors.New("this build of bacon gives containers no GPU")
	}
	if err != nil {
		s.NoGPU = err.Error()
		return fmt.Errorf("no GPU for Android: SwiftShader draws its screen on the CPU, slowly: %w (--label bacon.gpu=off for SwiftShader without this warning)", err)
	}
	s.GPU = true
	return nil
}
