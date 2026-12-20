package winstub

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The image a stub starts from: a PE of one page of code (a brk), without
// imports. Its code never runs (the loader stops at its breakpoint first,
// and bacon takes the thread over), so nothing else is needed: bacon's own
// image would do, but a stub's token cannot read it (sandbox_windows.go),
// and would put the Go runtime's code in every stub.
//
// It is kept in the user's cache, under the name of this program
// (procname: Task Manager and the like show the processes of a container
// under its image's name), and used again: an executable file that is new
// makes each process started from it slower for a while (it is scanned).
// The file grants reading and executing to Everyone and to RESTRICTED (a
// stub's restricting SIDs), and everything to the user and SYSTEM. bacon
// keeps it open without sharing writes, and checks what is in it then.

var (
	imageOnce sync.Once
	imagePath string
	imageErr  error
)

// stubImage returns the path of the image, written if needed on first use.
func stubImage() (string, error) {
	imageOnce.Do(func() { imagePath, imageErr = openImage() })
	return imagePath, imageErr
}

// PrepareImage writes the image for stubs of the program exe, for a process
// that may not write it itself (package lockdown).
func PrepareImage(exe string) error {
	h, _, err := openImageFor(exe)
	if err == nil {
		windows.CloseHandle(h)
	}
	return err
}

func openImage() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		exe = "bacon.exe"
	}
	_, path, err := openImageFor(exe) // stays open
	return path, err
}

func openImageFor(exe string) (windows.Handle, string, error) {
	img := peImage()
	cache, err := os.UserCacheDir()
	if err != nil {
		return 0, "", fmt.Errorf("winstub: %w", err)
	}
	sum := sha256.Sum256(img)
	dir := filepath.Join(cache, "bacon", "stub-"+hex.EncodeToString(sum[:8]))
	path := filepath.Join(dir, filepath.Base(exe))
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, "", err
	}
	var last error
	for try := 0; try < 100; try++ {
		// Kept open, which no writer can share.
		h, err := windows.CreateFile(p16, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			got := make([]byte, len(img)+1)
			var n uint32
			if err := windows.ReadFile(h, got, &n, nil); err == nil && bytes.Equal(got[:n], img) {
				return h, path, nil
			}
			windows.CloseHandle(h)
			// Not ours (or not all written yet: another bacon writes it).
			last = fmt.Errorf("winstub: %s is not the stub image", path)
			if try > 10 {
				windows.DeleteFile(p16)
			}
		} else if err == windows.ERROR_FILE_NOT_FOUND || err == windows.ERROR_PATH_NOT_FOUND {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return 0, "", fmt.Errorf("winstub: %w", err)
			}
			last = writeImage(p16, img)
			continue
		} else {
			last = fmt.Errorf("winstub: open %s: %w", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return 0, "", last
}

func writeImage(p16 *uint16, img []byte) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("winstub: the user: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FA;;;SY)(A;;FRFX;;;WD)(A;;FRFX;;;RC)")
	if err != nil {
		return fmt.Errorf("winstub: the stub image's security: %w", err)
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	w, err := windows.CreateFile(p16, windows.GENERIC_WRITE, 0, sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return fmt.Errorf("winstub: create the stub image: %w", err) // another bacon was first, say
	}
	var n uint32
	err = windows.WriteFile(w, img, &n, nil)
	windows.CloseHandle(w)
	if err != nil || int(n) != len(img) {
		windows.DeleteFile(p16)
		return fmt.Errorf("winstub: write the stub image: %v", err)
	}
	return nil
}

// peImage returns the image: an ARM64 console program whose entry point is
// brk #0xF000.
func peImage() []byte {
	const (
		fileAlign = 0x200
		pageAlign = 0x1000
		text      = 0x1000 // its RVA
	)
	b := make([]byte, 2*fileAlign)
	le := binary.LittleEndian
	copy(b, "MZ")
	le.PutUint32(b[0x3C:], 0x40) // e_lfanew
	pe := b[0x40:]
	copy(pe, "PE\x00\x00")
	coff := pe[4:]
	le.PutUint16(coff[0:], 0xAA64) // ARM64
	le.PutUint16(coff[2:], 1)      // sections
	le.PutUint16(coff[16:], 240)   // optional header
	le.PutUint16(coff[18:], 0x22)  // executable, large address aware
	o := coff[20:]
	le.PutUint16(o[0:], 0x20B) // PE32+
	le.PutUint32(o[4:], fileAlign)
	le.PutUint32(o[16:], text) // entry point
	le.PutUint32(o[20:], text) // base of code
	le.PutUint64(o[24:], 0x1_4000_0000)
	le.PutUint32(o[32:], pageAlign)
	le.PutUint32(o[36:], fileAlign)
	le.PutUint16(o[40:], 6) // OS 6.2 (10.0 is refused)
	le.PutUint16(o[42:], 2)
	le.PutUint16(o[48:], 6)
	le.PutUint16(o[50:], 2)              // subsystem 6.2
	le.PutUint32(o[56:], text+pageAlign) // size of image
	le.PutUint32(o[60:], fileAlign)      // size of headers
	le.PutUint16(o[68:], 3)              // console
	le.PutUint16(o[70:], 0x8160)         // terminal server aware (slower without), high entropy VA, dynamic base, NX
	le.PutUint64(o[72:], 0x10_0000)      // stack reserve
	le.PutUint64(o[80:], 0x1000)         // stack commit
	le.PutUint64(o[88:], 0x10_0000)      // heap reserve
	le.PutUint64(o[96:], 0x1000)         // heap commit
	le.PutUint32(o[108:], 16)            // data directories (all empty)
	sec := o[240:]
	copy(sec, ".text")
	le.PutUint32(sec[8:], 4) // virtual size
	le.PutUint32(sec[12:], text)
	le.PutUint32(sec[16:], fileAlign) // raw size
	le.PutUint32(sec[20:], fileAlign) // raw offset
	le.PutUint32(sec[36:], 0x6000_0020)
	le.PutUint32(b[fileAlign:], 0xD43E_0000) // brk #0xF000
	return b
}
