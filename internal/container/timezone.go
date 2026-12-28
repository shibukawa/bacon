package container

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HostTimeZone is the host's time zone by IANA's name (Asia/Tokyo), for
// Android, which follows the host's as the SDK's emulator does; "" if the
// host does not say.
func HostTimeZone() string {
	if tz, ok := strings.CutPrefix(os.Getenv("TZ"), ":"); ok || tz != "" {
		if name := zoneName(tz); name != "" {
			return name
		}
	}
	return hostTimeZone()
}

// zoneName is the IANA name in a TZ value or a path of zoneinfo, if it is
// one that Go knows.
func zoneName(s string) string {
	if i := strings.LastIndex(s, "zoneinfo/"); i >= 0 {
		s = s[i+len("zoneinfo/"):]
	}
	if s == "" || strings.HasPrefix(s, "/") || s == "localtime" {
		return ""
	}
	if _, err := time.LoadLocation(s); err != nil {
		return ""
	}
	return s
}

// unixTimeZone is where Linux and macOS say it: the link /etc/localtime
// (to .../zoneinfo/Asia/Tokyo), else Debian's /etc/timezone.
func unixTimeZone() string {
	if p, err := os.Readlink("/etc/localtime"); err == nil {
		if !filepath.IsAbs(p) {
			p = filepath.Join("/etc", p)
		}
		if name := zoneName(filepath.ToSlash(p)); name != "" {
			return name
		}
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		return zoneName(strings.TrimSpace(string(b)))
	}
	return ""
}
