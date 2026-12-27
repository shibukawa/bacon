package kernel

import "strings"

// Devices says what an Android container has of the host's devices, a line
// each (the GPU, sound, cameras, location, video codecs): what the viewers
// print when they connect (screen.Server.Devices). It is known once the
// kernel's devices are set up (SetupMounts); the codecs are probed then if
// Android has not had them yet.
func (k *Kernel) Devices() []string {
	if !k.Android {
		return nil
	}
	var l []string
	if k.GPU {
		l = append(l, "GPU: the host's (Vulkan through Venus)")
	} else if k.NoGPU != "" {
		l = append(l, "GPU: none, SwiftShader draws on the CPU ("+k.NoGPU+")")
	} else {
		l = append(l, "GPU: none, SwiftShader draws on the CPU")
	}
	switch {
	case k.snd == nil:
		l = append(l, "sound: off")
	case k.snd.mode == AudioAll:
		l = append(l, "sound: speaker and microphone")
	case k.Audio == AudioAll:
		l = append(l, "sound: speaker (the host has no microphone)")
	default:
		l = append(l, "sound: speaker")
	}
	switch {
	case !k.Cameras:
		l = append(l, "cameras: off")
	case len(k.cams) == 0:
		l = append(l, "cameras: none (the host has no camera)")
	default:
		var names []string
		for _, c := range k.cams {
			s := c.name
			if c.facing != "" {
				s += " (" + c.facing + ")"
			}
			names = append(names, s)
		}
		l = append(l, "cameras: "+strings.Join(names, ", "))
	}
	if k.Location {
		l = append(l, "location: the host's, or a place set in the viewer (Location)")
	} else {
		l = append(l, "location: off")
	}
	if names := hostCodecs().names(); len(names) > 0 {
		for i, n := range names {
			names[i] = codecNames[n]
		}
		l = append(l, "video codecs: "+strings.Join(names, ", ")+" (the host's hardware)")
	} else {
		l = append(l, "video codecs: none of the host's hardware (Android's software codecs)")
	}
	return l
}

// codecNames are the codecs of gfHostCodecs as people know them.
var codecNames = map[string]string{
	"avcdec": "H.264 decoder", "hevcdec": "HEVC decoder", "av1dec": "AV1 decoder",
	"avcenc": "H.264 encoder", "hevcenc": "HEVC encoder",
}
