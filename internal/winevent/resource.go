//go:build windows

package winevent

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"unicode/utf16"
	"unsafe"
)

// Who reads the log gets the texts and field names from a DLL with two
// resources, which normally Microsoft's message compiler makes from the
// manifest. It is part of the Windows SDK; building them here instead avoids a
// binary in the repository that nobody can check. The layout of WEVT_TEMPLATE
// follows what the compiler produces for Windows' own DLLs.

var le = binary.LittleEndian

const eventMessageID = 0xb0000000 // plus the event ID

func utf16z(s string) []byte {
	var b []byte
	for _, c := range append(utf16.Encode([]rune(s)), 0) {
		b = le.AppendUint16(b, c)
	}
	return b
}

func align(b []byte, n int) []byte {
	for len(b)%n != 0 {
		b = append(b, 0)
	}
	return b
}

// sized returns the string as most tables hold it, after its size.
func sized(s string) []byte {
	z := align(utf16z(s), 4)
	return append(le.AppendUint32(nil, uint32(len(z)+4)), z...)
}

func guidBytes(p unsafe.Pointer) []byte { return bytes.Clone((*[16]byte)(p)[:]) }

// wevtTemplate builds the WEVT_TEMPLATE resource. All offsets in it count from
// its start.
func wevtTemplate() []byte {
	u32 := le.AppendUint32
	put := func(b []byte, at, v int) { le.PutUint32(b[at:], uint32(v)) }

	b := append([]byte("CRIM"), 0, 0, 0, 0)
	b = le.AppendUint16(b, 5) // version 5.1
	b = le.AppendUint16(b, 1)
	b = u32(b, 1) // providers
	b = append(b, guidBytes(unsafe.Pointer(&providerGUID))...)
	b = u32(b, uint32(len(b)+4))

	wevt := len(b)
	b = append(b, "WEVT\x00\x00\x00\x00"...)
	b = u32(b, 0xffffffff) // no message for the provider's name
	b = u32(b, 8)          // tables
	offsets := map[string]int{}
	kinds := []struct {
		sig  string
		kind uint32
	}{{"CHAN", 5}, {"TTBL", 7}, {"PRVA", 13}, {"OPCO", 2}, {"LEVL", 0}, {"TASK", 1}, {"KEYW", 3}, {"EVNT", 4}}
	for _, k := range kinds {
		b = u32(b, k.kind)
		offsets[k.sig] = len(b)
		b = u32(b, 0)
	}
	// table adds a table; fill appends what follows signature, size and count.
	table := func(sig string, count int, fill func()) {
		start := len(b)
		put(b, offsets[sig], start)
		b = append(b, sig...)
		b = u32(b, 0)
		b = u32(b, uint32(count))
		fill()
		put(b, start+4, len(b)-start)
	}

	table("CHAN", 1, func() {
		b = u32(b, 0)
		b = u32(b, uint32(len(b)+12)) // name
		b = u32(b, channelValue)
		b = u32(b, 0xffffffff)
		b = append(b, sized(ChannelName)...)
	})
	templates := map[*event]int{}
	table("TTBL", len(events), func() {
		for _, e := range events {
			start := len(b)
			templates[e] = start
			b = append(b, "TEMP\x00\x00\x00\x00"...)
			b = u32(b, uint32(len(e.fields)))
			b = u32(b, uint32(len(e.fields)))
			items := len(b)
			b = u32(b, 0)
			b = u32(b, 1) // EventData
			x := binXML(e.fields)
			id := sha256.Sum256(x) // only has to be unique
			b = append(b, id[:16]...)
			b = align(append(b, x...), 4)
			put(b, items, len(b))
			names := make([]int, len(e.fields))
			for i, f := range e.fields {
				b = u32(b, 0)
				b = append(b, byte(f.typ), byte(f.typ), 0, 0)
				b = u32(b, 0)
				b = u32(b, 0) // count and length
				names[i] = len(b)
				b = u32(b, 0)
			}
			for i, f := range e.fields {
				put(b, names[i], len(b))
				b = append(b, sized(f.name)...)
			}
			put(b, start+4, len(b)-start)
		}
	})
	table("PRVA", 1, func() {
		b = u32(b, 0x10000001)
		b = u32(b, uint32(len(b)+4))
		b = align(append(b, utf16z(ProviderName)...), 4)
	})
	table("OPCO", 0, func() {})
	levels := map[uint8]int{}
	table("LEVL", 2, func() {
		names := []struct {
			level uint8
			name  string
		}{{levelWarning, "win:Warning"}, {levelInfo, "win:Informational"}}
		at := len(b)
		for _, l := range names {
			levels[l.level] = len(b)
			b = u32(b, uint32(l.level))
			b = u32(b, 0x50000000|uint32(l.level))
			b = u32(b, 0)
		}
		for i, l := range names {
			put(b, at+12*i+8, len(b))
			b = append(b, sized(l.name)...)
		}
	})
	table("TASK", 0, func() {})
	table("KEYW", 0, func() {})
	table("EVNT", len(events), func() {
		b = u32(b, 0)
		for _, e := range events {
			b = le.AppendUint16(b, e.id)
			b = append(b, 0, channelValue, e.level, 0, 0, 0) // version, channel, level, opcode, task
			b = le.AppendUint64(b, channelKeyword)
			b = u32(b, eventMessageID|uint32(e.id))
			b = u32(b, uint32(templates[e]))
			b = u32(b, 0) // opcode
			b = u32(b, uint32(levels[e.level]))
			b = append(b, make([]byte, 12)...) // task, keywords
			b = u32(b, 0x80)
		}
	})
	put(b, wevt+4, len(b)-wevt)
	put(b, 4, len(b))
	return b
}

// binXML is the body of an event with the given fields,
// <EventData><Data Name="...">VALUE</Data>...</EventData>, in the form the
// event log stores it.
func binXML(fields []field) []byte {
	name := func(s string) []byte {
		var h uint32
		for _, c := range []byte(s) {
			h = h*65599 + uint32(c)
		}
		b := le.AppendUint16(nil, uint16(h))
		b = le.AppendUint16(b, uint16(len(s)))
		return append(b, utf16z(s)...)
	}
	element := func(token byte, content []byte) []byte {
		b := []byte{token, 0xff, 0xff}
		b = le.AppendUint32(b, uint32(len(content)))
		return append(b, content...)
	}
	data := append(name("EventData"), 2)
	for i, f := range fields {
		attr := append([]byte{6}, name("Name")...)
		v := utf16z(f.name)
		attr = append(attr, 5, 1)
		attr = le.AppendUint16(attr, uint16(len(f.name)))
		attr = append(attr, v[:len(v)-2]...)
		d := name("Data")
		d = le.AppendUint32(d, uint32(len(attr)))
		d = append(append(d, attr...), 2)
		d = append(le.AppendUint16(append(d, 0x0d), uint16(i)), byte(f.typ), 4)
		data = append(data, element(0x41, d)...)
	}
	b := append([]byte{0x0f, 1, 1, 0}, element(1, append(data, 4))...)
	return append(b, 0)
}

// messageTable builds the RT_MESSAGETABLE resource.
func messageTable() []byte {
	type message struct {
		id   uint32
		text string
	}
	msgs := []message{{0x50000000 | levelWarning, "Warning"}, {0x50000000 | levelInfo, "Information"}}
	for _, e := range events {
		msgs = append(msgs, message{eventMessageID | uint32(e.id), e.message})
	}
	b := le.AppendUint32(nil, uint32(len(msgs)))
	at := len(b)
	b = append(b, make([]byte, 12*len(msgs))...)
	for i, m := range msgs { // a block of IDs each
		le.PutUint32(b[at+12*i:], m.id)
		le.PutUint32(b[at+12*i+4:], m.id)
		le.PutUint32(b[at+12*i+8:], uint32(len(b)))
		t := align(utf16z(m.text+"\r\n"), 4)
		b = le.AppendUint16(b, uint16(len(t)+4))
		b = le.AppendUint16(b, 1) // UTF-16
		b = append(b, t...)
	}
	return b
}

// resourceDLL is a DLL without code that holds both resources.
func resourceDLL() []byte {
	const (
		rva        = 0x1000
		headerSize = 0x200
		english    = 0x409
	)
	u16, u32 := le.AppendUint16, le.AppendUint32
	wevt, msgs := align(wevtTemplate(), 8), messageTable()

	// Resource directory: type -> ID 1 -> language -> data. Named types come
	// before numbered ones.
	const dirs = 16 + 2*8
	dir := func(b []byte, named, ids int) []byte {
		b = append(b, make([]byte, 12)...)
		return u16(u16(b, uint16(named)), uint16(ids))
	}
	const (
		idDir    = dirs            // two of 24 bytes
		langDir  = idDir + 2*24    // two of 24 bytes
		dataDesc = langDir + 2*24  // two of 16 bytes
		typeName = dataDesc + 2*16 // counted string
	)
	name := u16(nil, 13)
	name = align(append(name, utf16z("WEVT_TEMPLATE")[:26]...), 8)
	dataAt := align(make([]byte, typeName+len(name)), 8)
	r := dir(nil, 1, 1)
	r = u32(u32(r, 1<<31|typeName), 1<<31|idDir)
	r = u32(u32(r, 11), 1<<31|(idDir+24)) // RT_MESSAGETABLE
	for i := range uint32(2) {
		r = u32(u32(dir(r, 0, 1), 1), 1<<31|(langDir+24*i))
	}
	for i := range uint32(2) {
		r = u32(u32(dir(r, 0, 1), english), dataDesc+16*i)
	}
	off := rva + uint32(len(dataAt))
	r = u32(u32(r, off), uint32(len(wevt)))
	r = append(r, make([]byte, 8)...)
	r = u32(u32(r, off+uint32(len(wevt))), uint32(len(msgs)))
	r = append(r, make([]byte, 8)...)
	r = align(append(r, name...), 8)
	r = append(append(r, wevt...), msgs...)
	size := uint32(len(r))
	r = align(r, 0x200)

	h := make([]byte, 64)
	copy(h, "MZ")
	le.PutUint32(h[60:], 64)
	h = append(h, "PE\x00\x00"...)
	h = u16(u16(h, 0x8664), 1) // x64, one section; the machine does not matter for resources
	h = append(h, make([]byte, 12)...)
	h = u16(u16(h, 240), 0x2022) // optional header; DLL, executable, large addresses
	o := make([]byte, 240)
	le.PutUint16(o, 0x20b) // PE32+
	le.PutUint32(o[8:], uint32(len(r)))
	le.PutUint64(o[24:], 0x180000000) // image base
	le.PutUint32(o[32:], 0x1000)      // section alignment
	le.PutUint32(o[36:], 0x200)       // file alignment
	le.PutUint16(o[40:], 6)           // OS version
	le.PutUint16(o[48:], 6)           // subsystem version
	le.PutUint32(o[56:], rva+(size+0xfff)&^0xfff)
	le.PutUint32(o[60:], headerSize)
	le.PutUint16(o[68:], 2)     // GUI
	le.PutUint16(o[70:], 0x540) // DEP, ASLR, no SEH
	le.PutUint32(o[108:], 16)   // data directories
	le.PutUint32(o[112+2*8:], rva)
	le.PutUint32(o[112+2*8+4:], size)
	h = append(h, o...)
	h = append(h, ".rsrc\x00\x00\x00"...)
	h = u32(u32(u32(u32(h, size), rva), uint32(len(r))), headerSize)
	h = append(h, make([]byte, 12)...)
	h = u32(h, 0x40000040) // initialized data, readable
	return append(align(h, headerSize), r...)
}
