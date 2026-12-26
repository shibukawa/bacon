package main

import (
	"bytes"
	"debug/macho"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
)

// infoPlist puts an Info.plist into the __TEXT,__info_plist section of a
// macOS program, which is where macOS looks for one in a program that is not
// in a bundle: what it says when it asks for the microphone, say. The C
// linker does it with -sectcreate; Go's own linker, which bacon builds with
// (no cgo), cannot. Run it before codesign: it breaks the signature.
func infoPlist(args []string) error {
	fl := flag.NewFlagSet("infoplist", flag.ExitOnError)
	plist := fl.String("plist", "", "the Info.plist")
	fl.Parse(args)
	if *plist == "" || fl.NArg() != 1 {
		usage()
	}
	data, err := os.ReadFile(*plist)
	if err != nil {
		return err
	}
	prog := fl.Arg(0)
	b, err := os.ReadFile(prog)
	if err != nil {
		return err
	}
	out, err := addInfoPlist(b, compactPlist(data))
	if err != nil {
		return fmt.Errorf("%s: %w", prog, err)
	}
	return os.WriteFile(prog, out, 0o755)
}

// compactPlist is an Info.plist without its comments and the white space
// between its elements: the room it goes into is about 1.2 KB, and the
// comments are for people reading the file.
func compactPlist(b []byte) []byte {
	for {
		i := bytes.Index(b, []byte("<!--"))
		if i < 0 {
			break
		}
		j := bytes.Index(b[i:], []byte("-->"))
		if j < 0 {
			break
		}
		b = append(b[:i:i], b[i+j+3:]...)
	}
	var out []byte
	for _, line := range bytes.Split(b, []byte("\n")) {
		out = append(out, bytes.TrimSpace(line)...)
	}
	return append(out, '\n')
}

const (
	machHeaderSize = 32 // mach_header_64
	segmentSize    = 72 // segment_command_64
	sectionSize    = 80 // section_64
)

// addInfoPlist inserts the section into the room that the linker leaves
// between the load commands and the first section of __TEXT: the section's
// header into the load command of __TEXT (the commands after it move up),
// its data at the end of that room. Nothing else moves.
func addInfoPlist(b, plist []byte) ([]byte, error) {
	f, err := macho.NewFile(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	if f.Magic != macho.Magic64 || f.ByteOrder != binary.LittleEndian {
		return nil, errors.New("not a 64-bit little-endian Mach-O program")
	}
	text := f.Segment("__TEXT")
	if text == nil || text.Offset != 0 {
		return nil, errors.New("no __TEXT segment at the start of the file")
	}
	if f.Section("__info_plist") != nil {
		return nil, errors.New("has an Info.plist already")
	}
	first := uint64(text.Filesz)
	for _, s := range f.Sections {
		if s.Seg == "__TEXT" && s.Size > 0 {
			first = min(first, uint64(s.Offset))
		}
	}
	end := machHeaderSize + uint64(f.Cmdsz) + sectionSize // of the load commands, then
	at := (first - uint64(len(plist))) &^ 7
	if uint64(len(plist)) > first || at < end {
		return nil, fmt.Errorf("no room for %d bytes: the load commands end at %d, the code begins at %d", len(plist), end-sectionSize, first)
	}

	// Find the load command of __TEXT.
	off := uint64(machHeaderSize)
	textCmd := uint64(0)
	for i := uint32(0); i < f.Ncmd; i++ {
		cmd := binary.LittleEndian.Uint32(b[off:])
		size := uint64(binary.LittleEndian.Uint32(b[off+4:]))
		if cmd == uint32(macho.LoadCmdSegment64) && string(bytes.TrimRight(b[off+8:off+24], "\x00")) == "__TEXT" {
			textCmd = off
		}
		off += size
	}
	if textCmd == 0 {
		return nil, errors.New("no load command of __TEXT")
	}
	nsects := binary.LittleEndian.Uint32(b[textCmd+64:])
	cmdsize := uint64(binary.LittleEndian.Uint32(b[textCmd+4:]))
	// Before the other sections, as its address is.
	ins := textCmd + segmentSize
	// The room must be empty: what the section's header and data take.
	if !zero(b[off:off+sectionSize]) || !zero(b[at:at+uint64(len(plist))]) {
		return nil, errors.New("the room after the load commands is not empty")
	}

	out := bytes.Clone(b)
	// The commands from ins on move up by one section header.
	copy(out[ins+sectionSize:off+sectionSize], b[ins:off])
	s := out[ins : ins+sectionSize]
	clear(s)
	copy(s[0:16], "__info_plist")
	copy(s[16:32], "__TEXT")
	binary.LittleEndian.PutUint64(s[32:], text.Addr+at)       // addr
	binary.LittleEndian.PutUint64(s[40:], uint64(len(plist))) // size
	binary.LittleEndian.PutUint32(s[48:], uint32(at))         // offset
	binary.LittleEndian.PutUint32(s[52:], 0)                  // align 2^0
	binary.LittleEndian.PutUint32(s[64:], 0)                  // S_REGULAR
	binary.LittleEndian.PutUint32(out[textCmd+4:], uint32(cmdsize+sectionSize))
	binary.LittleEndian.PutUint32(out[textCmd+64:], nsects+1)
	binary.LittleEndian.PutUint32(out[20:], f.Cmdsz+sectionSize) // sizeofcmds
	copy(out[at:], plist)

	// Read back.
	g, err := macho.NewFile(bytes.NewReader(out))
	if err != nil {
		return nil, fmt.Errorf("after adding the section: %w", err)
	}
	got, err := g.Section("__info_plist").Data()
	if err != nil || !bytes.Equal(got, plist) {
		return nil, errors.New("the section does not read back")
	}
	return out, nil
}

func zero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
