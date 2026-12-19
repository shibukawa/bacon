//go:build !darwin && !windows

package hostos

import "os"

// readDNS reads /etc/resolv.conf. With systemd-resolved it names the stub
// at 127.0.0.53, which bacon (on the host) can ask and which knows the
// domains of each link, as of VPNs.
func readDNS() DNS {
	b, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return DNS{}
	}
	return parseResolvConf(b)
}
