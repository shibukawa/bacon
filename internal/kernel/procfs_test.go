//go:build windows

package kernel

import (
	"regexp"
	"testing"
)

func TestRandomUUID(t *testing.T) {
	v4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for i := 0; i < 10000; i++ {
		u := randomUUID()
		if !v4.MatchString(u) {
			t.Fatalf("not a v4 UUID: %q", u)
		}
		if seen[u] {
			t.Fatalf("duplicate UUID: %q", u)
		}
		seen[u] = true
	}
}

func TestBootID(t *testing.T) {
	read := func(k *Kernel, name string) string {
		n := k.procSys().GenDir()["kernel"].GenDir()["random"].GenDir()[name]
		return string(n.Gen())
	}
	a, b := &Kernel{bootID: randomUUID()}, &Kernel{bootID: randomUUID()}
	if got := read(a, "boot_id"); got != a.bootID+"\n" || got != read(a, "boot_id") {
		t.Errorf("boot_id not stable: %q", got)
	}
	if read(a, "boot_id") == read(b, "boot_id") {
		t.Error("boot_id shared between kernels")
	}
	if read(a, "uuid") == read(a, "uuid") {
		t.Error("uuid repeated")
	}
}
