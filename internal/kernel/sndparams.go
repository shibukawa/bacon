package kernel

import (
	"encoding/binary"
	"math"
	"math/bits"

	"github.com/shibukawa/bacon/internal/audio"
	. "github.com/shibukawa/bacon/internal/linux"
)

// Negotiation of ALSA hardware parameters: the configuration space of struct
// snd_pcm_hw_params is narrowed by what the device can do and by the
// relations between its parameters.

// Indexes of hw parameters (SNDRV_PCM_HW_PARAM_*).
const (
	hwAccess      = 0
	hwFormat      = 1
	hwSubformat   = 2
	hwSampleBits  = 8
	hwFrameBits   = 9
	hwChannels    = 10
	hwRate        = 11
	hwPeriodTime  = 12
	hwPeriodSize  = 13
	hwPeriodBytes = 14
	hwPeriods     = 15
	hwBufferTime  = 16
	hwBufferSize  = 17
	hwBufferBytes = 18
	hwTickTime    = 19
)

const (
	hwParamsSize = 608

	accessMmapInterleaved = 0
	accessRWInterleaved   = 3

	infoMmap          = 0x1
	infoMmapValid     = 0x2
	infoInterleaved   = 0x100
	infoBlockTransfer = 0x10000
	infoPause         = 0x80000
)

// sndFormats maps SNDRV_PCM_FORMAT_* to sample encodings.
var sndFormats = map[int]audio.Encoding{
	0: audio.S8, 1: audio.U8, 2: audio.S16LE, 3: audio.S16BE, 6: audio.S24In32LE, 7: audio.S24In32BE,
	10: audio.S32LE, 11: audio.S32BE, 14: audio.F32LE, 15: audio.F32BE, 20: audio.MuLaw, 21: audio.ALaw,
	32: audio.S24LE, 33: audio.S24BE,
}

// interval is struct snd_interval.
type interval struct {
	min, max         uint32
	openMin, openMax bool
	integer          bool
}

func fixed(v uint32) interval { return interval{min: v, max: v, integer: true} }

func (i interval) single() bool {
	return i.min == i.max || i.min+1 == i.max && (i.openMin || i.openMax)
}

// value returns the value of a single interval (its lower end otherwise).
func (i interval) value() uint32 {
	if i.openMin && !i.openMax {
		return i.max
	}
	return i.min
}

func (i interval) empty() bool {
	return i.min > i.max || i.min == i.max && (i.openMin || i.openMax)
}

// refine intersects i with v and reports whether i changed.
func (i *interval) refine(v interval) bool {
	old := *i
	if i.min < v.min {
		i.min, i.openMin = v.min, v.openMin
	} else if i.min == v.min && v.openMin {
		i.openMin = true
	}
	if i.max > v.max {
		i.max, i.openMax = v.max, v.openMax
	} else if i.max == v.max && v.openMax {
		i.openMax = true
	}
	i.integer = i.integer || v.integer
	if i.integer {
		if i.openMin {
			i.min, i.openMin = i.min+1, false
		}
		if i.openMax && i.max > 0 {
			i.max, i.openMax = i.max-1, false
		}
	} else if !i.openMin && !i.openMax && i.min == i.max {
		i.integer = true
	}
	return *i != old
}

// first and last narrow the interval to its lowest or highest value.
func (i *interval) first() {
	if i.single() {
		return
	}
	if i.openMin {
		i.max, i.openMax = i.min+1, true
	} else {
		i.max, i.openMax = i.min, false
	}
}

func (i *interval) last() {
	if i.single() {
		return
	}
	if i.openMax {
		i.min, i.openMin = i.max-1, true
	} else {
		i.min, i.openMin = i.max, false
	}
}

// ratio returns a*b/c.
func ratio(a, b, c interval) interval {
	div := func(x, y, z uint32) (q uint64, exact bool) {
		if z == 0 {
			return math.MaxUint32, true
		}
		p := uint64(x) * uint64(y)
		if q = p / uint64(z); q > math.MaxUint32 {
			return math.MaxUint32, true
		}
		return q, p%uint64(z) == 0
	}
	lo, loExact := div(a.min, b.min, c.max)
	hi, hiExact := div(a.max, b.max, c.min)
	r := interval{
		min: uint32(lo), openMin: !loExact || a.openMin || b.openMin || c.openMax,
		max: uint32(hi), openMax: !hiExact || a.openMax || b.openMax || c.openMin,
	}
	if hi == math.MaxUint32 {
		r.openMax = false
	} else if !hiExact {
		r.max++
	}
	return r
}

type hwParams struct {
	masks     [3][8]uint32
	intervals [20]interval // from hwSampleBits on
}

func parseHwParams(b []byte) *hwParams {
	le := binary.LittleEndian
	p := &hwParams{}
	for m := range p.masks {
		for w := range p.masks[m] {
			p.masks[m][w] = le.Uint32(b[4+m*32+w*4:])
		}
	}
	for i := hwSampleBits; i <= hwTickTime; i++ {
		o := 260 + (i-hwSampleBits)*12
		f := le.Uint32(b[o+8:])
		p.intervals[i] = interval{le.Uint32(b[o:]), le.Uint32(b[o+4:]), f&1 != 0, f&2 != 0, f&4 != 0}
	}
	return p
}

// store writes the parameters back, with the masks and intervals that
// differ from before marked in cmask.
func (p *hwParams) store(b []byte) {
	le := binary.LittleEndian
	before := parseHwParams(b)
	changed := uint32(0)
	for m := range p.masks {
		if p.masks[m] != before.masks[m] {
			changed |= 1 << m
		}
		for w, v := range p.masks[m] {
			le.PutUint32(b[4+m*32+w*4:], v)
		}
	}
	for i := hwSampleBits; i <= hwTickTime; i++ {
		iv := p.intervals[i]
		if iv != before.intervals[i] {
			changed |= 1 << i
		}
		o := 260 + (i-hwSampleBits)*12
		f := uint32(0)
		for n, set := range []bool{iv.openMin, iv.openMax, iv.integer} {
			if set {
				f |= 1 << n
			}
		}
		le.PutUint32(b[o:], iv.min)
		le.PutUint32(b[o+4:], iv.max)
		le.PutUint32(b[o+8:], f)
	}
	le.PutUint32(b[512:], 0) // rmask
	le.PutUint32(b[516:], changed)
	le.PutUint32(b[520:], infoMmap|infoMmapValid|infoInterleaved|infoBlockTransfer|infoPause)
	le.PutUint32(b[524:], 0)
	if iv := p.intervals[hwSampleBits]; iv.single() {
		le.PutUint32(b[524:], iv.value())
	}
	if iv := p.intervals[hwRate]; iv.single() {
		le.PutUint32(b[528:], iv.value())
		le.PutUint32(b[532:], 1)
	}
	le.PutUint64(b[536:], 0) // fifo size
}

// Device limits. Windows moves sound every 10 ms, so shorter periods would
// only make applications underrun.
var sndLimits = map[int]interval{
	hwChannels:    {min: 1, max: audio.MaxChannels, integer: true},
	hwRate:        {min: 4000, max: 192000, integer: true},
	hwPeriodTime:  {min: 10000, max: math.MaxUint32},
	hwBufferTime:  {min: 30000, max: math.MaxUint32},
	hwPeriodSize:  {min: 1, max: math.MaxUint32, integer: true},
	hwPeriods:     {min: 2, max: 1024, integer: true},
	hwBufferBytes: {min: 1, max: 4 << 20, integer: true},
	hwBufferSize:  {min: 1, max: math.MaxUint32, integer: true},
	hwSampleBits:  {min: 8, max: 32, integer: true},
	hwFrameBits:   {min: 8, max: 32 * audio.MaxChannels, integer: true},
}

// hwRules lists result = k * a * b / c, where b and c are optional.
var hwRules = []struct {
	result, a, b, c int
	k               uint32
}{
	{hwFrameBits, hwSampleBits, hwChannels, 0, 1},
	{hwSampleBits, hwFrameBits, 0, hwChannels, 1},
	{hwChannels, hwFrameBits, 0, hwSampleBits, 1},
	{hwFrameBits, hwPeriodBytes, 0, hwPeriodSize, 8},
	{hwFrameBits, hwBufferBytes, 0, hwBufferSize, 8},
	{hwRate, hwPeriodSize, 0, hwPeriodTime, 1e6},
	{hwRate, hwBufferSize, 0, hwBufferTime, 1e6},
	{hwPeriods, hwBufferSize, 0, hwPeriodSize, 1},
	{hwPeriodSize, hwBufferSize, 0, hwPeriods, 1},
	{hwPeriodSize, hwPeriodBytes, 0, hwFrameBits, 8},
	{hwBufferSize, hwPeriodSize, hwPeriods, 0, 1},
	{hwBufferSize, hwBufferBytes, 0, hwFrameBits, 8},
	{hwPeriodTime, hwPeriodSize, 0, hwRate, 1e6},
	{hwBufferTime, hwBufferSize, 0, hwRate, 1e6},
}

// hwProducts lists result = a * b / k.
var hwProducts = []struct {
	result, a, b int
	k            uint32
}{
	{hwPeriodSize, hwPeriodTime, hwRate, 1e6},
	{hwBufferSize, hwBufferTime, hwRate, 1e6},
	{hwPeriodBytes, hwPeriodSize, hwFrameBits, 8},
	{hwBufferBytes, hwBufferSize, hwFrameBits, 8},
}

// refine narrows the parameters to what the device can do.
func (p *hwParams) refine() error {
	var formats [8]uint32
	for f := range sndFormats {
		formats[f/32] |= 1 << (f % 32)
	}
	access := [8]uint32{1<<accessMmapInterleaved | 1<<accessRWInterleaved}
	for m, allowed := range [3][8]uint32{access, formats, {1}} {
		for w := range allowed {
			p.masks[m][w] &= allowed[w]
		}
	}
	for i, l := range sndLimits {
		p.intervals[i].refine(l)
	}
	for changed := true; changed; {
		changed = false
		if p.masks[hwAccess] == [8]uint32{} || p.masks[hwSubformat] == [8]uint32{} {
			return EINVAL
		}
		// The sample size follows from the formats left, and the other way round.
		sizes := interval{min: math.MaxUint32, integer: true}
		for f, e := range sndFormats {
			bit := uint32(1) << (f % 32)
			if p.masks[hwFormat][f/32]&bit == 0 {
				continue
			}
			n := uint32(e.Size() * 8)
			if iv := p.intervals[hwSampleBits]; n < iv.min || n > iv.max {
				p.masks[hwFormat][f/32] &^= bit
				changed = true
				continue
			}
			sizes.min, sizes.max = min(sizes.min, n), max(sizes.max, n)
		}
		narrow := func(i int, v interval) {
			if p.intervals[i].refine(v) {
				changed = true
			}
		}
		narrow(hwSampleBits, sizes)
		for _, r := range hwRules {
			b, c := fixed(r.k), fixed(1)
			if r.b != 0 {
				b = p.intervals[r.b]
			}
			if r.c != 0 {
				c = p.intervals[r.c]
			}
			narrow(r.result, ratio(p.intervals[r.a], b, c))
		}
		for _, r := range hwProducts {
			narrow(r.result, ratio(p.intervals[r.a], p.intervals[r.b], fixed(r.k)))
		}
		for _, iv := range p.intervals[hwSampleBits:] {
			if iv.empty() {
				return EINVAL
			}
		}
	}
	return nil
}

// choose picks one configuration out of those left.
func (p *hwParams) choose() error {
	for m := range p.masks {
		found := false
		for w, v := range p.masks[m] {
			if found {
				v = 0
			}
			p.masks[m][w] = v & -v
			found = found || v != 0
		}
		if err := p.refine(); err != nil {
			return err
		}
	}
	for _, i := range []int{hwChannels, hwRate, hwPeriodTime, hwBufferSize, hwPeriodSize, hwTickTime} {
		if i == hwBufferSize {
			p.intervals[i].last()
		} else {
			p.intervals[i].first()
		}
		if err := p.refine(); err != nil {
			return err
		}
	}
	return nil
}

func (p *hwParams) format() int {
	for w, v := range p.masks[hwFormat] {
		if v != 0 {
			return w*32 + bits.TrailingZeros32(v)
		}
	}
	return -1
}

// alsaLayout is ALSA's channel order for surround sound.
func alsaLayout(ch int) []uint32 {
	l := []uint32{
		audio.FrontLeft, audio.FrontRight, audio.BackLeft, audio.BackRight,
		audio.FrontCenter, audio.LFE, audio.SideLeft, audio.SideRight,
	}
	switch ch {
	case 4, 5, 6, 8:
		return l[:ch]
	}
	return nil
}
