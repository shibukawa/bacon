//go:build windows

package container

import (
	"fmt"
	"path"
	"strings"

	"github.com/shibukawa/tct/internal/kernel"
)

// AddDevice adds a device in the syntax of docker run --device:
// PATH[:CONTAINERPATH][:PERMISSIONS]. There is no Linux host to take devices
// from; the known names stand for devices tct emulates.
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
	default:
		return fmt.Errorf("device %s: not available in tct", host)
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
