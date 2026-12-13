package kernel

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/net/http2/hpack"
)

// http2Sniffer reads the frames of a client of HTTP/2 as far as that is needed
// to find the traceparent headers of its requests. gRPC is HTTP/2, too.
//
// Headers are compressed with a table that the client builds with them. Its
// entries are counted from the newest, so a connection that is not followed
// from the start can be read, too: only older entries are unknown. The value
// of traceparent is new in most requests and so is not in the table. Where
// the name is unknown, the strict format of the value is enough.
type http2Sniffer struct {
	head  []byte // of a frame, if it has not arrived completely
	left  int    // of the frame
	block []byte // compressed headers of a request, until they are complete
	in    bool   // the frame is a part of block
	open  bool   // another frame with headers must follow
	flags byte   // of the frame
	// stream is that of the last frame with headers, and last the newest that
	// had some before it. Headers after the body have the stream again.
	stream, last uint32
	table        []http2Field // the newest is the last
}

// http2Field is what matters of a header.
type http2Field struct {
	name          http2Name
	trace, parent string // empty if it is not for a trace
}

type http2Name uint8

const (
	nameUnknown http2Name = iota // sent before the connection was followed
	nameOther
	nameTraceparent
)

const (
	http2Preface = "PRI * HTTP/2.0" // the first line, then
	http2Rest    = "\r\nSM\r\n\r\n"

	frameHead     = 9
	maxHTTP2Block = 64 << 10
	// maxHTTP2Table is more than fit in the usual 4 KiB (128).
	maxHTTP2Table = 1024
	staticFields  = 61 // traceparent is not one of them

	flagEndHeaders, flagPadded, flagPriority = 0x4, 0x8, 0x20
)

var huffTraceparent = hpack.AppendHuffmanString(nil, "traceparent")

// startsFrame reports whether b, which arrived at some time of a connection,
// may start with a frame of a client. If it does not after all, the frames
// that follow make no sense soon.
func startsFrame(b []byte) bool {
	if len(b) < frameHead {
		return false
	}
	flags := [9]byte{0: 0x9, 1: 0x2d, 4: 0x1, 6: 0x1} // by type
	return b[0] == 0 && b[1] <= 0x40 && b[3] <= 8 && b[4]&^flags[b[3]] == 0 && b[5]&0x80 == 0 && (&http2Sniffer{}).frame(b[:frameHead])
}

// feed reads what arrived. It returns false if that is not HTTP/2.
func (h *http2Sniffer) feed(b []byte, found func(trace, parent string)) bool {
	for len(b) > 0 {
		if h.left > 0 {
			n := min(h.left, len(b))
			if h.in {
				h.block = append(h.block, b[:n]...)
			}
			h.left -= n
			b = b[n:]
		} else {
			n := min(frameHead-len(h.head), len(b))
			head := b[:n]
			if n < frameHead {
				h.head = append(h.head, head...)
				head = h.head
			}
			b = b[n:]
			if len(head) < frameHead {
				return true
			}
			h.head = h.head[:0]
			if !h.frame(head) {
				return false
			}
		}
		if h.left == 0 && h.in && !h.endPart(found) {
			return false
		}
	}
	return true
}

// frame starts a frame.
func (h *http2Sniffer) frame(head []byte) bool {
	size := int(head[0])<<16 | int(head[1])<<8 | int(head[2])
	kind, stream := head[3], binary.BigEndian.Uint32(head[5:])&^(1<<31)
	h.left, h.in, h.flags = size, false, head[4]
	if h.open != (kind == 9) || h.open && stream != h.stream {
		return false
	}
	ok := true
	switch kind {
	case 0: // DATA
		ok = stream&1 == 1
	case 1, 9: // HEADERS, CONTINUATION
		ok = stream&1 == 1 && len(h.block)+size <= maxHTTP2Block
		h.in, h.open, h.stream = true, true, stream
		if kind == 9 {
			h.flags &= flagEndHeaders
		}
	case 2: // PRIORITY
		ok = size == 5 && stream != 0
	case 3: // RST_STREAM
		ok = size == 4 && stream != 0
	case 4: // SETTINGS
		ok = size%6 == 0 && stream == 0
	case 5: // PUSH_PROMISE, only from servers
		ok = false
	case 6: // PING
		ok = size == 8 && stream == 0
	case 7: // GOAWAY
		ok = size >= 8 && stream == 0
	case 8: // WINDOW_UPDATE
		ok = size == 4
	}
	return ok
}

// endPart is called at the end of a frame with headers.
func (h *http2Sniffer) endPart(found func(trace, parent string)) bool {
	h.in = false
	if h.flags&(flagPadded|flagPriority) != 0 && !h.unpad() {
		return false
	}
	if h.flags&flagEndHeaders == 0 {
		return true
	}
	h.open = false
	f, ok := h.read(h.block)
	h.block = h.block[:0]
	if cap(h.block) > 4<<10 {
		h.block = nil
	}
	if ok && f.trace != "" && h.stream > h.last {
		found(f.trace, f.parent)
	}
	h.last = max(h.last, h.stream)
	return ok
}

// unpad removes from the first part of the headers what is not compressed.
func (h *http2Sniffer) unpad() bool {
	b, pad := h.block, 0
	if h.flags&flagPadded != 0 {
		if len(b) == 0 {
			return false
		}
		pad, b = int(b[0]), b[1:]
	}
	if h.flags&flagPriority != 0 {
		if len(b) < 5 {
			return false
		}
		b = b[5:]
	}
	if pad > len(b) {
		return false
	}
	h.block = b[:len(b)-pad]
	return true
}

// read reads the headers of a request (RFC 7541) and returns the first that is
// for a trace.
func (h *http2Sniffer) read(b []byte) (out http2Field, ok bool) {
	for len(b) > 0 {
		var f http2Field
		var i int
		switch c := b[0]; {
		case c&0x80 != 0: // in the table
			if i, b, ok = hpackInt(b, 7); !ok || i == 0 {
				return out, false
			}
			f = h.entry(i)
		case c&0xe0 == 0x20: // the size of the table; older entries go
			if _, b, ok = hpackInt(b, 5); !ok {
				return out, false
			}
			continue
		default:
			add, bits := c&0x40 != 0, 4
			if add {
				bits = 6
			}
			if i, b, ok = hpackInt(b, bits); !ok {
				return out, false
			}
			if i > 0 {
				f.name = h.entry(i).name
			} else {
				var s []byte
				var huff bool
				if s, huff, b, ok = hpackString(b); !ok {
					return out, false
				}
				f.name = nameOther
				if huff && bytes.Equal(s, huffTraceparent) || !huff && string(s) == "traceparent" {
					f.name = nameTraceparent
				}
			}
			var s []byte
			var huff bool
			if s, huff, b, ok = hpackString(b); !ok {
				return out, false
			}
			if f.name != nameOther {
				f.trace, f.parent = traceOf(s, huff)
				if f.trace != "" {
					f.name = nameTraceparent
				}
			}
			if add {
				if len(h.table) == 2*maxHTTP2Table {
					h.table = h.table[:copy(h.table, h.table[maxHTTP2Table:])]
				}
				h.table = append(h.table, f)
			}
		}
		if out.trace == "" {
			out = f
		}
	}
	return out, true
}

func (h *http2Sniffer) entry(i int) http2Field {
	if i <= staticFields {
		return http2Field{name: nameOther}
	}
	if i -= staticFields; i > len(h.table) {
		return http2Field{}
	}
	return h.table[len(h.table)-i]
}

func traceOf(v []byte, huff bool) (trace, parent string) {
	if huff {
		if len(v) < 30 || len(v) > 200 {
			return "", ""
		}
		s, err := hpack.HuffmanDecodeToString(v)
		if err != nil {
			return "", ""
		}
		v = []byte(s)
	}
	if trace, parent, ok := parseTraceparent(v); ok {
		return trace, parent
	}
	return "", ""
}

// hpackInt reads a number that starts in the low bits of b.
func hpackInt(b []byte, bits int) (n int, rest []byte, ok bool) {
	if len(b) == 0 {
		return 0, nil, false
	}
	most := 1<<bits - 1
	n, b = int(b[0])&most, b[1:]
	if n < most {
		return n, b, true
	}
	for shift := 0; shift <= 21 && len(b) > 0; shift += 7 {
		c := b[0]
		b = b[1:]
		n += int(c&0x7f) << shift
		if c&0x80 == 0 {
			return n, b, true
		}
	}
	return 0, nil, false
}

func hpackString(b []byte) (s []byte, huff bool, rest []byte, ok bool) {
	if len(b) == 0 {
		return nil, false, nil, false
	}
	huff = b[0]&0x80 != 0
	n, b, ok := hpackInt(b, 7)
	if !ok || n > len(b) {
		return nil, false, nil, false
	}
	return b[:n], huff, b[n:], true
}
