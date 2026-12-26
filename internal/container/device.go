package container

import (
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

// SetScreen sets the size of the screen that /dev/dri/card0 brings, from
// the label bacon.screen (screen.ParseMode); an empty v keeps the phone's.
func (s *Spec) SetScreen(v string) error {
	if v == "" || s.Screen == nil {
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

// AndroidDefaults gives a container of Android what a phone has, without
// options: binder and root's privileges (init needs both), the screen and
// its touch panel, sound (and the microphone, if the host has one), and the
// host's cameras; the GPU follows (AndroidGPU), the sensors and the GPS
// come with Android anyway. Labels turn parts off: bacon.audio=off (or
// output, without the microphone), bacon.camera=off, bacon.gpu=off.
func (s *Spec) AndroidDefaults(labels map[string]string) error {
	off := func(label string) bool {
		switch strings.ToLower(labels[label]) {
		case "off", "false", "0", "no":
			return true
		}
		return false
	}
	devs := []string{"/dev/binder", "/dev/dri/card0"}
	switch a := strings.ToLower(labels["bacon.audio"]); {
	case off("bacon.audio"):
	case a == "output":
		devs = append(devs, "/dev/snd/pcmC0D0p")
	default:
		devs = append(devs, "/dev/snd")
	}
	if !off("bacon.camera") {
		devs = append(devs, "/dev/video0")
	}
	for _, d := range devs {
		if err := s.AddDevice(d); err != nil {
			return err
		}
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
// CPU. The label bacon.gpu=off (label is its value) keeps SwiftShader.
func (s *Spec) AndroidGPU(label string) {
	if s.GPU || !s.Android || s.Screen == nil || !kernel.GPUSupported {
		return
	}
	switch strings.ToLower(label) {
	case "off", "false", "0", "no":
		return
	}
	if !virgl.ImportsScreens() {
		return // no virglrenderer beside bacon, or one that cannot draw windows
	}
	s.GPU = true
}
