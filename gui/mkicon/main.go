// Command mkicon writes the icon of the app for packages: PNGs of an
// .iconset for macOS's iconutil, and an .ico for Windows.
//
//	go run ./mkicon -iconset bacon.iconset -ico bacon.ico
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/shibukawa/bacon/gui/icon"
)

func main() {
	iconset := flag.String("iconset", "", "directory for an .iconset")
	ico := flag.String("ico", "", "file for an .ico")
	flag.Parse()
	if *iconset != "" {
		if err := os.MkdirAll(*iconset, 0o755); err != nil {
			fail(err)
		}
		for _, s := range []int{16, 32, 128, 256, 512} {
			write(filepath.Join(*iconset, fmt.Sprintf("icon_%dx%d.png", s, s)), icon.App(s))
			write(filepath.Join(*iconset, fmt.Sprintf("icon_%dx%d@2x.png", s, s)), icon.App(2*s))
		}
	}
	if *ico != "" {
		write(*ico, makeICO([]int{16, 24, 32, 48, 64, 256}))
	}
}

// makeICO puts PNGs of the sizes into an .ico, which Windows reads since
// Vista.
func makeICO(sizes []int) []byte {
	var head, data bytes.Buffer
	binary.Write(&head, binary.LittleEndian, [3]uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for _, s := range sizes {
		p := icon.App(s)
		dim := uint8(s)
		if s >= 256 {
			dim = 0
		}
		head.Write([]byte{dim, dim, 0, 0})
		binary.Write(&head, binary.LittleEndian, [2]uint16{1, 32})
		binary.Write(&head, binary.LittleEndian, [2]uint32{uint32(len(p)), uint32(offset + data.Len())})
		data.Write(p)
	}
	return append(head.Bytes(), data.Bytes()...)
}

func write(name string, b []byte) {
	if err := os.WriteFile(name, b, 0o644); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "mkicon:", err)
	os.Exit(1)
}
