package kernel

import (
	"strings"
	"testing"
)

func TestSysctls(t *testing.T) {
	k := &Kernel{}
	k.Conf.Sysctls = map[string]string{"net.core.somaxconn": "77", "net.ipv4.ip_forward": "0", "kernel.shmmax": "5", "fs.mqueue.msg_max": "9"}
	read := func(p string) string {
		n := k.withSysctls(k.procSys(), "")
		for _, e := range strings.Split(p, "/") {
			if n = n.GenDir()[e]; n == nil {
				return "missing"
			}
		}
		return strings.TrimSpace(string(n.Gen()))
	}
	for p, want := range map[string]string{
		"net/core/somaxconn": "77", "net/ipv4/ip_forward": "0", "kernel/shmmax": "5", "fs/mqueue/msg_max": "9",
	} {
		if got := read(p); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
	if got := read("kernel/ostype"); got != "Linux" { // the others stay
		t.Errorf("kernel/ostype: %q", got)
	}
}

func TestMountsText(t *testing.T) {
	k := &Kernel{}
	k.Conf.ReadOnlyRoot, k.Conf.ShmSize = true, 1<<20
	k.Conf.Mounts = []MountInfo{{"bacon", "/a b", "ext4", "ro,relatime"}}
	m, i := k.mountsText(), k.mountinfoText()
	for _, want := range []string{"overlay / overlay ro,", "size=1024k", "bacon /a\\040b ext4 ro,relatime 0 0\n"} {
		if !strings.Contains(m, want) {
			t.Errorf("no %q in %s", want, m)
		}
	}
	for _, l := range strings.Split(strings.TrimSpace(i), "\n") {
		if f := strings.Fields(l); len(f) != 10 || f[6] != "-" {
			t.Errorf("mountinfo: %q", l)
		}
	}
}
