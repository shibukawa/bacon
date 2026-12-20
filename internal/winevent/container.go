package winevent

import (
	"strings"
	"unicode"
)

// Container names the container an event is about.
type Container struct {
	Name  string
	ID    string
	Image string
}

// printable keeps containers, which choose the names of their files, from
// faking further lines in the text of an event or making it too long.
func printable(s string) string {
	const limit = 1024
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}
