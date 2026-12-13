//go:build windows

package container

import "testing"

func TestExtraHost(t *testing.T) {
	for in, want := range map[string]string{
		"db:10.0.0.1":      "10.0.0.1\tdb\n",
		"db:host-gateway":  "10.89.255.254\tdb\n",
		"v6:::1":           "::1\tv6\n",
		"v6:[2001:db8::1]": "2001:db8::1\tv6\n",
		"nothing":          "",
		":10.0.0.1":        "",
	} {
		if got := extraHost(in, "10.89.255.254"); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}
