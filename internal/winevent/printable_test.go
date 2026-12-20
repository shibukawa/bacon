package winevent

import (
	"strings"
	"testing"
)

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
