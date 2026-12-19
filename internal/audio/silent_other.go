//go:build !windows && !linux && !(darwin && cgo)

package audio

import "sync"

// Host is the host's audio system. There is none for this OS, or for a
// macOS build without cgo, which the Core Audio backend needs: every
// stream runs on a silent clock, so playback is discarded and recording
// returns silence, in real time, as Backend requires.
type Host struct {
	// Logf reports why a device cannot be used. Optional.
	Logf func(format string, args ...any)
}

// SystemName names the host's audio devices ("host output"); ShortName
// and LongName name its audio system in /proc/asound/cards.
const (
	SystemName = "host"
	ShortName  = "no audio"
	LongName   = "no host audio"
)

var reportOnce sync.Once

func (h *Host) Play(p Player) Stream {
	h.report()
	return openSilent(&silentStream{format: p.Format, lock: p.Lock, pull: p.Pull, tick: p.Tick})
}

func (h *Host) Record(r Recorder) Stream {
	h.report()
	return openSilent(&silentStream{format: r.Format, lock: r.Lock, push: r.Push, tick: r.Tick})
}

func (h *Host) report() {
	if h.Logf != nil {
		reportOnce.Do(func() {
			h.Logf("audio: no host audio support on this OS, or in this build (macOS needs cgo); sound is discarded")
		})
	}
}
