//go:build unix

package hostos

import "testing"

func TestQuoteEnv(t *testing.T) {
	for v, want := range map[string]string{
		"unix:///home/me/.local/share/bacon/docker.sock":            "X=unix:///home/me/.local/share/bacon/docker.sock",
		"unix:///Users/me/Library/Application Support/bacon/d.sock": "X='unix:///Users/me/Library/Application Support/bacon/d.sock'",
		"it's": `X='it'\''s'`,
	} {
		if got := QuoteEnv("X", v); got != want {
			t.Errorf("%q: %s, want %s", v, got, want)
		}
	}
}
