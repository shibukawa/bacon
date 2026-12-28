package container

import "testing"

func TestZoneName(t *testing.T) {
	for in, want := range map[string]string{
		"/usr/share/zoneinfo/Asia/Tokyo":          "Asia/Tokyo",
		"/var/db/timezone/zoneinfo/Europe/Berlin": "Europe/Berlin",
		"Asia/Tokyo":                           "Asia/Tokyo",
		"/etc/localtime":                       "",
		"/usr/share/zoneinfo/Nowhere/Atlantis": "",
		"":                                     "",
	} {
		if got := zoneName(in); got != want {
			t.Errorf("zoneName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHostTimeZoneTZ(t *testing.T) {
	t.Setenv("TZ", ":Europe/Paris")
	if got := HostTimeZone(); got != "Europe/Paris" {
		t.Errorf("TZ=:Europe/Paris: %q", got)
	}
	t.Setenv("TZ", "")
	t.Log("the host's:", HostTimeZone())
}
