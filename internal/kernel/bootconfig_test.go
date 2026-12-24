package kernel

import "testing"

func TestWithVulkan(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"a=1\nandroidboot.hardware.vulkan=pastel\nb=2\n", "a=1\nandroidboot.hardware.vulkan=virtio\nb=2\n"},
		{"a=1\n", "a=1\nandroidboot.hardware.vulkan=virtio\n"},
		{"", "androidboot.hardware.vulkan=virtio\n"},
	} {
		if got := string(withVulkan([]byte(c.in), "virtio")); got != c.want {
			t.Errorf("%q: %q, want %q", c.in, got, c.want)
		}
	}
}
