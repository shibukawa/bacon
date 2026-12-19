package container

import "github.com/shibukawa/bacon/internal/kernel"

// Uses says what a container uses of the host besides files, for Confine.
type Uses struct {
	Video bool // the codecs of the GPUs
	Sound bool
	GPU   bool
}

// Uses returns what the container uses.
func (s *Spec) Uses() Uses {
	return Uses{Video: s.Video, Sound: s.Audio != kernel.AudioNone, GPU: s.GPU}
}
