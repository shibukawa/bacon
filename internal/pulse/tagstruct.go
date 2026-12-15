package pulse

import (
	"encoding/binary"
	"errors"
	"sort"
	"time"

	"github.com/shibukawa/bacon/internal/audio"
)

// The tagged values that make up a control message.

type sampleSpec struct {
	format   uint8
	channels uint8
	rate     uint32
}

func (s sampleSpec) encoding() audio.Encoding { return encodings[s.format] }
func (s sampleSpec) frame() int               { return int(s.channels) * s.encoding().Size() }

func (s sampleSpec) valid() bool {
	return int(s.format) < len(encodings) && s.channels >= 1 && s.channels <= audio.MaxChannels && s.rate >= 1 && s.rate <= 384000
}

func (s sampleSpec) usec(bytes int64) uint64 {
	if bytes <= 0 {
		return 0
	}
	return uint64(bytes) / uint64(s.frame()) * 1e6 / uint64(s.rate)
}

func (s sampleSpec) bytes(d time.Duration) int {
	return int(int64(d)*int64(s.rate)/int64(time.Second)) * s.frame()
}

// encodings is indexed by pa_sample_format_t.
var encodings = []audio.Encoding{
	audio.U8, audio.ALaw, audio.MuLaw, audio.S16LE, audio.S16BE, audio.F32LE, audio.F32BE,
	audio.S32LE, audio.S32BE, audio.S24LE, audio.S24BE, audio.S24In32LE, audio.S24In32BE,
}

var formatNames = []string{"u8", "aLaw", "uLaw", "s16le", "s16be", "float32le", "float32be", "s32le", "s32be", "s24le", "s24be", "s24-32le", "s24-32be"}

type proplist map[string]string // values without the trailing NUL

type formatInfo struct {
	encoding uint8
	props    proplist
}

const encodingPCM = 1

type timeval struct{ sec, usec uint32 }

func now() timeval {
	t := time.Now()
	return timeval{uint32(t.Unix()), uint32(t.Nanosecond() / 1000)}
}

type writer struct{ b []byte }

func (w *writer) raw32(v uint32) { w.b = binary.BigEndian.AppendUint32(w.b, v) }

func (w *writer) u32(v uint32) *writer { w.b = append(w.b, 'L'); w.raw32(v); return w }
func (w *writer) u8(v uint8) *writer   { w.b = append(w.b, 'B', v); return w }

func (w *writer) tag64(tag byte, v uint64) *writer {
	w.b = binary.BigEndian.AppendUint64(append(w.b, tag), v)
	return w
}
func (w *writer) u64(v uint64) *writer  { return w.tag64('R', v) }
func (w *writer) s64(v int64) *writer   { return w.tag64('r', uint64(v)) }
func (w *writer) usec(v uint64) *writer { return w.tag64('U', v) }

func (w *writer) str(s string) *writer {
	w.b = append(append(append(w.b, 't'), s...), 0)
	return w
}
func (w *writer) null() *writer { w.b = append(w.b, 'N'); return w }

func (w *writer) boolean(v bool) *writer {
	if v {
		w.b = append(w.b, '1')
	} else {
		w.b = append(w.b, '0')
	}
	return w
}

func (w *writer) spec(s sampleSpec) *writer {
	w.b = append(w.b, 'a', s.format, s.channels)
	w.raw32(s.rate)
	return w
}

func (w *writer) chmap(m []byte) *writer {
	w.b = append(append(w.b, 'm', byte(len(m))), m...)
	return w
}

func (w *writer) cvolume(v []uint32) *writer {
	w.b = append(w.b, 'v', byte(len(v)))
	for _, x := range v {
		w.raw32(x)
	}
	return w
}

func (w *writer) volume(v uint32) *writer { w.b = append(w.b, 'V'); w.raw32(v); return w }

func (w *writer) time(t timeval) *writer {
	w.b = append(w.b, 'T')
	w.raw32(t.sec)
	w.raw32(t.usec)
	return w
}

func (w *writer) props(p proplist) *writer {
	w.b = append(w.b, 'P')
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n := uint32(len(p[k]) + 1)
		w.str(k).u32(n)
		w.b = append(w.b, 'x')
		w.raw32(n)
		w.b = append(append(w.b, p[k]...), 0)
	}
	return w.null()
}

func (w *writer) format(f formatInfo) *writer {
	w.b = append(w.b, 'f')
	return w.u8(f.encoding).props(f.props)
}

var errMessage = errors.New("pulse: malformed message")

// reader decodes a message. After an error it returns zero values; check err
// once at the end.
type reader struct {
	b   []byte
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil || n < 0 || n > len(r.b) {
		r.err = errMessage
		return make([]byte, min(max(n, 0), 16))
	}
	b := r.b[:n]
	r.b = r.b[n:]
	return b
}

func (r *reader) tag(want byte) {
	if b := r.take(1); r.err == nil && b[0] != want {
		r.err = errMessage
	}
}

func (r *reader) raw32() uint32 { return binary.BigEndian.Uint32(r.take(4)) }
func (r *reader) u32() uint32   { r.tag('L'); return r.raw32() }
func (r *reader) u8() uint8     { r.tag('B'); return r.take(1)[0] }

func (r *reader) boolean() bool {
	switch b := r.take(1)[0]; b {
	case '1':
		return true
	case '0':
	default:
		r.err = errMessage
	}
	return false
}

// str returns a string and whether it was present (not NULL).
func (r *reader) str() (string, bool) {
	switch r.take(1)[0] {
	case 'N':
		return "", false
	case 't':
		for i, c := range r.b {
			if c == 0 {
				return string(r.take(i + 1)[:i]), true
			}
		}
	}
	r.err = errMessage
	return "", false
}

func (r *reader) spec() sampleSpec {
	r.tag('a')
	b := r.take(2)
	return sampleSpec{b[0], b[1], r.raw32()}
}

func (r *reader) chmap() []byte {
	r.tag('m')
	return append([]byte(nil), r.take(int(r.take(1)[0]))...)
}

func (r *reader) cvolume() []uint32 {
	r.tag('v')
	v := make([]uint32, r.take(1)[0])
	for i := range v {
		v[i] = r.raw32()
	}
	return v
}

func (r *reader) time() timeval {
	r.tag('T')
	return timeval{r.raw32(), r.raw32()}
}

func (r *reader) arbitrary() []byte {
	r.tag('x')
	return r.take(int(r.raw32()))
}

func (r *reader) props() proplist {
	r.tag('P')
	p := proplist{}
	for r.err == nil {
		k, ok := r.str()
		if !ok {
			break
		}
		r.u32()
		v := r.arbitrary()
		if n := len(v); n > 0 && v[n-1] == 0 {
			v = v[:n-1]
		}
		p[k] = string(v)
	}
	return p
}

func (r *reader) format() formatInfo {
	r.tag('f')
	return formatInfo{r.u8(), r.props()}
}
