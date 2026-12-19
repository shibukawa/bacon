package kernel

import (
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/a64"
)

func TestInterpHWCap(t *testing.T) {
	// The interpreter executes everything the hypervisors' guests are told
	// of.
	if interpHWCap != defaultHWCap {
		t.Errorf("interpreter HWCAP %#x, want %#x", interpHWCap, uint64(defaultHWCap))
	}
	// Without the optional features, only the base remains.
	want := uint64(hwcapFP | hwcapASIMD | hwcapDCPOP)
	if got := interpHWCapOf(a64.Features{}); got != want {
		t.Errorf("HWCAP without features %#x, want %#x", got, want)
	}
	if got := interpHWCapOf(a64.Features{AES: true}); got != want|hwcapAES|hwcapPMULL {
		t.Errorf("HWCAP with AES %#x", got)
	}
}

func TestCPUInfoFeatures(t *testing.T) {
	const want = "Features\t: fp asimd evtstrm aes pmull sha1 sha2 crc32 atomics fphp asimdhp cpuid asimdrdm lrcpc dcpop asimddp\n"
	if s := cpuinfo(nil); !strings.Contains(s, want) {
		t.Errorf("cpuinfo:\n%s\nwant %q", s, want)
	}
}
