// Package audio plays and records sound on the host. Streams exchange
// interleaved float32 frames with their owner; sample.go converts other
// sample formats, and the operating system resamples and mixes.
package audio

import (
	"sort"
	"sync"
)

// Speaker positions, as in WAVEFORMATEXTENSIBLE.dwChannelMask.
const (
	FrontLeft    = 0x1
	FrontRight   = 0x2
	FrontCenter  = 0x4
	LFE          = 0x8
	BackLeft     = 0x10
	BackRight    = 0x20
	FrontLeftOf  = 0x40
	FrontRightOf = 0x80
	BackCenter   = 0x100
	SideLeft     = 0x200
	SideRight    = 0x400
)

// MaxChannels is the largest channel count a stream can have.
const MaxChannels = 8

// Format describes the frames of a stream. Layout optionally gives the
// speaker of each channel.
type Format struct {
	Rate     int
	Channels int
	Layout   []uint32
}

// order returns the channel mask and, for each channel in the operating
// system's order, the index of that channel in the stream.
func (f Format) order() (mask uint32, perm []int) {
	perm = make([]int, f.Channels)
	for i := range perm {
		perm[i] = i
	}
	if len(f.Layout) != f.Channels {
		return 0, perm
	}
	for _, b := range f.Layout {
		if b == 0 || mask&b != 0 {
			return 0, perm // unknown or duplicate positions
		}
		mask |= b
	}
	sort.Slice(perm, func(i, j int) bool { return f.Layout[perm[i]] < f.Layout[perm[j]] })
	return mask, perm
}

// permute copies frames from src to dst so that channel i of dst is channel
// perm[i] of src.
func permute(dst, src []float32, perm []int) {
	n := len(perm)
	for off := 0; off+n <= len(src); off += n {
		for i, p := range perm {
			dst[off+i] = src[off+p]
		}
	}
}

func inverse(perm []int) []int {
	inv := make([]int, len(perm))
	for i, p := range perm {
		inv[p] = i
	}
	return inv
}

func identity(perm []int) bool {
	for i, p := range perm {
		if i != p {
			return false
		}
	}
	return true
}

// Stream is an open playback or recording stream. Except for Close, the
// methods must be called with the stream's lock held and do not block.
type Stream interface {
	// Start and Stop let the stream run and pause it. A stream starts paused.
	Start()
	Stop()
	// Flush discards the frames the device has taken but not played.
	Flush()
	// Queued is the (estimated) number of frames the device has taken but not
	// played. It is 0 only when everything has been played.
	Queued() int
	// Latency is the further delay, in frames, to the speaker or from the
	// microphone.
	Latency() int
	// Close ends the stream and waits for its callbacks. Call it without the
	// lock.
	Close()
}

// Player describes a playback stream. Pull is called with Lock held, fills
// dst with up to len(dst)/Channels frames and returns how many there were.
// Tick is called without the lock after the device made progress.
type Player struct {
	Format Format
	Lock   sync.Locker
	Pull   func(dst []float32) int
	Tick   func()
}

// Recorder describes a recording stream. Push is called with Lock held, Tick
// as for Player. With Loopback set, what the host plays is recorded instead
// of the microphone.
type Recorder struct {
	Format   Format
	Loopback bool
	Lock     sync.Locker
	Push     func(src []float32)
	Tick     func()
}

// Backend opens streams. Opening does not fail: without a usable device,
// playback discards the sound and recording returns silence, in real time.
type Backend interface {
	Play(Player) Stream
	Record(Recorder) Stream
}
