//go:build windows

package winevent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	tdh             = windows.NewLazySystemDLL("tdh.dll")
	tdhLoadBinary   = tdh.NewProc("TdhLoadManifestFromBinary")
	tdhLoadManifest = tdh.NewProc("TdhLoadManifest")
	tdhUnload       = tdh.NewProc("TdhUnloadManifest")
	tdhEventInfo    = tdh.NewProc("TdhGetManifestEventInformation")
)

// describe returns what Windows understood of an event: channel, level,
// message and the names and types of the fields.
func describe(t *testing.T, e *event) (channel, level, message, provider string, fields []field) {
	t.Helper()
	d := descriptor{id: e.id, channel: channelValue, level: e.level, keyword: channelKeyword}
	var size uint32
	tdhEventInfo.Call(uintptr(unsafe.Pointer(&providerGUID)), uintptr(unsafe.Pointer(&d)), 0, uintptr(unsafe.Pointer(&size)))
	if size == 0 {
		t.Fatalf("event %d: Windows does not know it", e.id)
	}
	b := make([]byte, size)
	if r, _, _ := tdhEventInfo.Call(uintptr(unsafe.Pointer(&providerGUID)), uintptr(unsafe.Pointer(&d)), uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size))); r != 0 {
		t.Fatalf("event %d: %v", e.id, syscall.Errno(r))
	}
	str := func(at int) string {
		off := le.Uint32(b[at:])
		if off == 0 {
			return ""
		}
		return windows.UTF16PtrToString((*uint16)(unsafe.Pointer(&b[off])))
	}
	// TRACE_EVENT_INFO: two GUIDs, the descriptor, decoding source, then
	// offsets: provider, level, channel, keywords, task, opcode, message, ...
	provider, level, channel, message = str(52), str(56), str(60), str(76)
	n := int(le.Uint32(b[100:]))
	for i := range n { // EVENT_PROPERTY_INFO
		p := 112 + 24*i
		fields = append(fields, field{str(p + 4), fieldType(le.Uint16(b[p+8:]))})
	}
	return
}

func check(t *testing.T) {
	t.Helper()
	for _, e := range events {
		channel, level, message, provider, fields := describe(t, e)
		t.Logf("%s | %s | %s | %q | %v", provider, channel, level, message, fields)
		if channel != ChannelName || provider != ProviderName {
			t.Errorf("event %d: channel %q, provider %q", e.id, channel, provider)
		}
		if got := strings.TrimSpace(strings.ReplaceAll(message, "\r\n", "%n")); got != e.message {
			t.Errorf("event %d: message %q, want %q", e.id, got, e.message)
		}
		if len(fields) != len(e.fields) {
			t.Fatalf("event %d: fields %v, want %v", e.id, fields, e.fields)
		}
		for i := range fields {
			if fields[i] != e.fields[i] {
				t.Errorf("event %d: field %v, want %v", e.id, fields[i], e.fields[i])
			}
		}
	}
}

// Windows must be able to read the DLL, which is built without its tools.
func TestResourceDLL(t *testing.T) {
	p := filepath.Join(t.TempDir(), "events.dll")
	if err := os.WriteFile(p, resourceDLL(), 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ := windows.UTF16PtrFromString(p)
	if r, _, _ := tdhLoadBinary.Call(uintptr(unsafe.Pointer(s))); r != 0 {
		t.Fatalf("load: %v", syscall.Errno(r))
	}
	defer tdhUnload.Call(uintptr(unsafe.Pointer(s)))
	check(t)
}

func TestManifest(t *testing.T) {
	p := filepath.Join(t.TempDir(), "events.man")
	if err := os.WriteFile(p, manifest(`C:\Program Files\a & b\tct-events.dll`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ := windows.UTF16PtrFromString(p)
	if r, _, _ := tdhLoadManifest.Call(uintptr(unsafe.Pointer(s))); r != 0 {
		t.Fatalf("load: %v", syscall.Errno(r))
	}
	defer tdhUnload.Call(uintptr(unsafe.Pointer(s)))
	check(t)
}

func TestWrite(t *testing.T) {
	if provider() == 0 {
		t.Fatal("not registered")
	}
	if r := write(evProcessStarted, "web", "0123456789ab", "nginx", uint32(1), uint32(0), uint32(0), "/usr/sbin/nginx"); r != 0 {
		t.Fatal(syscall.Errno(r))
	}
}

func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"/bin/sh":                 "/bin/sh",
		"/日本語":                    "/日本語",
		"/a\r\nfake":              "/a\uFFFD\uFFFDfake",
		"/a\x00b":                 "/a\uFFFDb",
		"/\u202egpj":              "/\uFFFDgpj",
		strings.Repeat("a", 2000): strings.Repeat("a", 1024) + "...",
	} {
		if got := printable(in); got != want {
			t.Errorf("printable(%q) = %q, want %q", in, got, want)
		}
	}
}

func BenchmarkNobodyListens(b *testing.B) {
	c := &Container{"web", "0123456789ab", "nginx:alpine"}
	for b.Loop() {
		ProcessStarted(c, 12, 1, 0, "/usr/sbin/nginx")
	}
}

// Without a listener this lacks only the copy into the kernel's buffers.
func BenchmarkWrite(b *testing.B) {
	for b.Loop() {
		write(evProcessStarted, "web", "0123456789ab", "nginx:alpine", uint32(12), uint32(1), uint32(0), "/usr/sbin/nginx")
	}
}
