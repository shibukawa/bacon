package kernel

import (
	"math"
	"math/rand"
	"testing"
)

// anyParams is what alsa-lib starts from (snd_pcm_hw_params_any).
func anyParams() *hwParams {
	p := &hwParams{}
	for m := range p.masks {
		for w := range p.masks[m] {
			p.masks[m][w] = math.MaxUint32
		}
	}
	for i := hwSampleBits; i <= hwTickTime; i++ {
		p.intervals[i] = interval{max: math.MaxUint32}
	}
	return p
}

func TestHwParamsChoose(t *testing.T) {
	p := anyParams()
	p.masks[hwFormat] = [8]uint32{1 << 2} // S16_LE
	p.intervals[hwChannels] = fixed(2)
	p.intervals[hwRate] = fixed(44100)
	p.intervals[hwPeriodSize] = fixed(1024)
	p.intervals[hwPeriods] = fixed(4)
	if err := p.refine(); err != nil {
		t.Fatal(err)
	}
	if err := p.choose(); err != nil {
		t.Fatal(err)
	}
	for i, want := range map[int]uint32{
		hwChannels: 2, hwRate: 44100, hwPeriodSize: 1024, hwPeriods: 4, hwBufferSize: 4096,
		hwBufferBytes: 16384, hwPeriodBytes: 4096, hwSampleBits: 16, hwFrameBits: 32,
	} {
		if iv := p.intervals[i]; !iv.single() || iv.value() != want {
			t.Errorf("parameter %d: %+v, want %d", i, iv, want)
		}
	}
	if p.format() != 2 {
		t.Errorf("format %d", p.format())
	}
	b := make([]byte, hwParamsSize)
	p.store(b)
	if *parseHwParams(b) != *p {
		t.Error("store and parse differ")
	}
}

func TestHwParamsLimits(t *testing.T) {
	for name, set := range map[string]func(p *hwParams){
		"format":   func(p *hwParams) { p.masks[hwFormat] = [8]uint32{1 << 4} }, // U16_LE
		"access":   func(p *hwParams) { p.masks[hwAccess] = [8]uint32{1 << 1} }, // MMAP_NONINTERLEAVED
		"channels": func(p *hwParams) { p.intervals[hwChannels] = fixed(9) },
		"rate":     func(p *hwParams) { p.intervals[hwRate] = fixed(384000) },
		"period":   func(p *hwParams) { p.intervals[hwPeriodTime] = interval{max: 5000} },
	} {
		p := anyParams()
		set(p)
		if p.refine() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Whatever the application asks for must give usable numbers or an error.
func TestHwParamsRandom(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	accepted := 0
	for n := 0; n < 20000; n++ {
		p := anyParams()
		for k := r.Intn(4); k >= 0; k-- {
			i := hwSampleBits + r.Intn(hwTickTime-hwSampleBits+1)
			lo := uint32(r.Uint64() >> (32 + r.Intn(32)))
			p.intervals[i] = interval{lo, lo + uint32(r.Uint64()>>(32+r.Intn(32))), r.Intn(4) == 0, r.Intn(4) == 0, r.Intn(2) == 0}
		}
		if p.refine() != nil || p.choose() != nil {
			continue
		}
		accepted++
		v := func(i int) uint64 { return uint64(p.intervals[i].value()) }
		enc, ok := sndFormats[p.format()]
		if !ok || v(hwChannels) < 1 || v(hwChannels) > 8 || v(hwRate) < 4000 || v(hwRate) > 192000 ||
			v(hwPeriodSize) == 0 || v(hwBufferSize) < v(hwPeriodSize) ||
			v(hwBufferSize)*v(hwChannels)*uint64(enc.Size()) > 4<<20 {
			t.Fatalf("bad configuration %+v", p)
		}
	}
	if accepted < 100 {
		t.Errorf("only %d configurations accepted", accepted)
	}
}
